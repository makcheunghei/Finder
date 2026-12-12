package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/preview"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"golang.org/x/sys/unix"
)

const mcpFileMaxInput = 4 << 20

type mcpFileMutation struct {
	source, input, output string
	edit, replace         bool
}

func mcpFileMutationArgs(args map[string]any, edit bool) (mcpFileMutation, error) {
	name, clientPath, err := mcpFilePathArgs(args)
	if err != nil {
		return mcpFileMutation{}, err
	}
	spec := mcpFileMutation{source: name, input: clientPath, output: clientPath, edit: edit}
	if edit {
		if saveAs, exists := args["save_as"]; exists {
			value, ok := saveAs.(string)
			if !ok || value == "" {
				return spec, mcpErr("INVALID_ARGUMENT", "save_as must be a nonempty path")
			}
			spec.output = value
		} else {
			spec.replace = true
		}
	} else {
		spec.replace, _ = args["overwrite"].(bool)
	}
	return spec, nil
}

func (s mcpFileMutation) resolve(a *App, ctx context.Context, grant mcpGrant) (mcpFileMutation, error) {
	action, scope := policy.Create, mcpFileCreateScope
	if s.replace {
		action, scope = policy.Modify, mcpFileModifyScope
	}
	if err := mcpFileNeed(grant, scope); err != nil {
		return s, err
	}
	if s.edit {
		if err := mcpFileNeed(grant, mcpFileReadScope); err != nil {
			return s, err
		}
	}
	if s.replace && !slices.Contains(a.cfg.MCP.ExclusiveWriteSources, s.source) {
		return s, mcpErr("UNSUPPORTED", "In-place replacement requires an exclusive-write source")
	}
	acl, err := a.policy.Snapshot(ctx, grant.Actor)
	if err != nil {
		return s, err
	}
	bound := s
	bound.output, err = mcpFileSourcePath(acl, s.source, s.output, action)
	if err != nil {
		return s, err
	}
	if s.output == "/" {
		return s, mcpErr("INVALID_ARGUMENT", "A source root cannot be written")
	}
	bound.input = bound.output
	if s.edit {
		bound.input, err = mcpFileSourcePath(acl, s.source, s.input, policy.View)
		if err != nil {
			return s, err
		}
		if !s.replace && bound.input == bound.output {
			return s, mcpErr("CONFLICT", "The save_as destination is the original file")
		}
	}
	return bound, nil
}

func (a *App) mcpReauthorizeWriteFile(ctx context.Context, grant mcpGrant, args map[string]any) error {
	return a.mcpReauthorizeFileMutation(ctx, grant, args, false)
}

func (a *App) mcpReauthorizeEditFile(ctx context.Context, grant mcpGrant, args map[string]any) error {
	return a.mcpReauthorizeFileMutation(ctx, grant, args, true)
}

func (a *App) mcpReauthorizeFileMutation(ctx context.Context, grant mcpGrant, args map[string]any, edit bool) error {
	spec, err := mcpFileMutationArgs(args, edit)
	if err != nil {
		return err
	}
	_, err = spec.resolve(a, ctx, grant)
	return err
}

func (a *App) mcpWriteFile(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	return a.mcpMutateFile(ctx, grant, args, false)
}

func (a *App) mcpEditFile(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	return a.mcpMutateFile(ctx, grant, args, true)
}

type mcpFilePrecondition struct{ version, hash string }

func mcpParseFilePrecondition(args map[string]any, required bool) (mcpFilePrecondition, error) {
	var p mcpFilePrecondition
	for key, dest := range map[string]*string{"expected_version": &p.version, "expected_hash": &p.hash} {
		if _, found := args[key]; !found {
			continue
		}
		value, err := mcpFileRequired(args, key)
		if err != nil {
			return p, err
		}
		*dest = value
	}
	if required && p.version == "" && p.hash == "" {
		return p, mcpErr("INVALID_ARGUMENT", "expected_version or expected_hash is required")
	}
	if !required && (p.version != "" || p.hash != "") {
		return p, mcpErr("INVALID_ARGUMENT", "Preconditions require an existing file")
	}
	if p.hash != "" {
		decoded, err := hex.DecodeString(p.hash)
		if err != nil || len(decoded) != sha256.Size {
			return p, mcpErr("INVALID_ARGUMENT", "expected_hash must contain a full SHA-256")
		}
		p.hash = strings.ToLower(p.hash)
	}
	return p, nil
}

type mcpFileChange struct {
	contents, oldText, newText string
}

func mcpParseFileChange(args map[string]any, edit bool) (mcpFileChange, error) {
	var change mcpFileChange
	if edit {
		oldText, err := mcpFileRequired(args, "old_str")
		if err != nil {
			return change, err
		}
		newText, err := mcpFileTextArg(args, "new_str")
		if err != nil {
			return change, err
		}
		change.oldText, change.newText = oldText, newText
	} else {
		content, err := mcpFileTextArg(args, "content")
		if err != nil {
			return change, err
		}
		change.contents = content
	}
	if len(change.contents)+len(change.oldText)+len(change.newText) > mcpFileMaxInput {
		return change, mcpErr("TOO_LARGE", "Text input exceeds the 4 MiB limit")
	}
	if strings.ContainsRune(change.contents, '\x00') || strings.ContainsRune(change.oldText, '\x00') ||
		strings.ContainsRune(change.newText, '\x00') {
		return change, mcpErr("INVALID_ARGUMENT", "Text cannot contain NUL characters")
	}
	return change, nil
}

func (a *App) mcpMutateFile(ctx context.Context, grant mcpGrant, args map[string]any, edit bool) (map[string]any, error) {
	spec, err := mcpFileMutationArgs(args, edit)
	if err != nil {
		return nil, err
	}
	precondition, err := mcpParseFilePrecondition(args, spec.replace || edit)
	if err != nil {
		return nil, err
	}
	change, err := mcpParseFileChange(args, edit)
	if err != nil {
		return nil, err
	}
	bound, err := spec.resolve(a, ctx, grant)
	if err != nil {
		return nil, err
	}
	unlock, err := a.lockJobPaths(ctx, jobPath{bound.source, bound.input}, jobPath{bound.source, path.Dir(bound.output)})
	if err != nil {
		return nil, err
	}
	defer unlock()

	var original *readTarget
	var content []byte
	if spec.replace || edit {
		action := policy.Modify
		if edit {
			action = policy.View
		}
		original, err = a.mcpOpenFile(ctx, grant, spec.source, spec.input, action)
		if err != nil {
			return nil, err
		}
		defer original.File.Close()
		if original.Path != bound.input || !original.Metadata.Identity.Known() {
			return nil, mcpErr("CONFLICT", "The source path or its identity changed")
		}
		if precondition.version != "" && precondition.version != a.mcpFileVersion(bound.source, original.Path, original.Metadata) {
			return nil, mcpErr("CONFLICT", "The expected version does not match")
		}
		if precondition.hash != "" || edit {
			content, err = mcpReadBounded(original, mcpFileMaxScan)
			if err != nil {
				return nil, err
			}
			if precondition.hash != "" && precondition.hash != digest(content) {
				return nil, mcpErr("CONFLICT", "The expected hash does not match")
			}
		}
	}
	if edit {
		mediaType := preview.MIME(path.Base(original.Path), original.File)
		content, err = mcpReplaceText(content, mediaType, change.oldText, change.newText)
		if err != nil {
			return nil, err
		}
	} else {
		content = []byte(change.contents)
	}

	disk := a.sources[bound.source]
	parent, err := disk.OpenWriteDir(source.FilesArea, mcpFileRelative(path.Dir(bound.output)))
	if err != nil {
		return nil, mcpFileError(err)
	}
	defer parent.Close()
	expectedParent, err := parent.Self()
	if err != nil {
		return nil, err
	}
	stage, err := disk.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		return nil, mcpFileError(err)
	}
	defer stage.Close()
	if !stage.SameMount(parent) {
		return nil, mcpFileError(unix.EXDEV)
	}
	stageName := mcpOpaque("mcp-file-")
	staged, err := stage.Create(stageName, 0600)
	if err != nil {
		return nil, mcpFileError(err)
	}
	defer staged.Close()
	identity, err := source.WriteFileInfo(staged)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := stage.Remove(stageName, identity); err == nil {
			_ = stage.Sync()
		} else if !errors.Is(err, fs.ErrNotExist) {
			a.log.Print("MCP could not remove a private staging file")
		}
	}()
	if err := mcpStageFile(staged, original, spec.replace, content); err != nil {
		return nil, mcpFileError(err)
	}
	if err := stage.Sync(); err != nil {
		return nil, err
	}

	var result map[string]any
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		live, err := a.mcpCurrentTx(ctx, tx, grant.ID)
		if err != nil {
			return err
		}
		if err := a.mcpCheckReservedSource(ctx, tx, live, args); err != nil {
			return err
		}
		confirmed, err := spec.resolve(a, ctx, live)
		if err != nil {
			return err
		}
		if confirmed != bound {
			return mcpErr("CONFLICT", "The authorized path changed")
		}
		meta, err := mcpPublishFile(disk, parent, stage, expectedParent, stageName, bound, original, staged)
		if err != nil {
			return mcpFileError(err)
		}
		result = map[string]any{
			"source": spec.source, "path": spec.output, "version": a.mcpFileVersion(spec.source, bound.output, meta),
			"hash": digest(content), "size": int64(len(content)),
		}
		return nil
	})
	return result, err
}

func mcpReplaceText(content []byte, mediaType, oldText, newText string) ([]byte, error) {
	if !mcpIsText(content, mediaType) {
		return nil, mcpErr("UNSUPPORTED", "The source is not valid text")
	}
	needle := []byte(oldText)
	at := bytes.Index(content, needle)
	if at < 0 || bytes.Contains(content[at+1:], needle) {
		return nil, mcpErr("CONFLICT", "old_str must match exactly once")
	}
	size := len(content) - len(oldText) + len(newText)
	if size > mcpFileMaxScan {
		return nil, mcpErr("TOO_LARGE", "Edited text exceeds the size limit")
	}
	result := make([]byte, 0, size)
	result = append(result, content[:at]...)
	result = append(result, newText...)
	return append(result, content[at+len(oldText):]...), nil
}

func mcpStageFile(staged *os.File, original *readTarget, replace bool, data []byte) error {
	if _, err := staged.Write(data); err != nil {
		return err
	}
	if replace {
		attrs, err := source.FileUserAttributes(original.File)
		if err != nil {
			return err
		}
		if err := source.SetFileUserAttributes(staged, attrs); err != nil {
			return err
		}
		if err := staged.Chmod(original.Metadata.Mode.Perm()); err != nil {
			return err
		}
	}
	return staged.Sync()
}

func mcpPublishFile(disk *source.Source, parent, stage *source.WriteDir, parentIdentity source.WriteInfo,
	stageName string, bound mcpFileMutation, original *readTarget, staged *os.File) (source.Metadata, error) {
	var meta source.Metadata
	dir := mcpFileRelative(path.Dir(bound.output))
	fresh, err := disk.OpenWriteDir(source.FilesArea, dir)
	if err != nil {
		return meta, err
	}
	defer fresh.Close()
	freshIdentity, err := fresh.Self()
	if err != nil || !freshIdentity.SameObject(parentIdentity) || !fresh.SameMount(parent) {
		return meta, unix.ESTALE
	}
	stagedInfo, err := source.WriteFileInfo(staged)
	if err != nil {
		return meta, err
	}
	listed, err := stage.Stat(stageName)
	if err != nil || !listed.SameRevision(stagedInfo) {
		return meta, unix.ESTALE
	}
	if original != nil {
		if err := mcpFileStillCurrent(original); err != nil {
			return meta, err
		}
	}
	name := path.Base(bound.output)
	if bound.replace {
		err = mcpReplaceExclusiveFile(disk, dir, fresh, stage, stageName, name, original)
	} else {
		err = stage.RenameNoReplace(stageName, fresh, name)
	}
	if err != nil {
		return meta, err
	}
	if err := errors.Join(stage.Sync(), fresh.Sync()); err != nil {
		return meta, err
	}
	meta, err = source.ReadMetadata(staged)
	if err != nil {
		return meta, err
	}
	published, err := disk.StatRead(mcpFileRelative(bound.output))
	if err != nil || previewGeneration(published) != previewGeneration(meta) {
		return meta, unix.ESTALE
	}
	return meta, nil
}

// Only an explicitly exclusive source can reach this helper. The caller holds
// the same pathname lock as the other Finder writers through the final rename.
func mcpReplaceExclusiveFile(disk *source.Source, dir string, parent, stage *source.WriteDir,
	stageName, name string, original *readTarget) error {
	from, err := os.Open(disk.StagePath)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := disk.OpenRead(dir)
	if err != nil {
		return err
	}
	defer to.Close()
	for _, check := range []struct {
		dir *source.WriteDir
		fd  *os.File
	}{{stage, from}, {parent, to}} {
		expected, err := check.dir.Self()
		if err != nil {
			return err
		}
		actual, err := source.WriteFileInfo(check.fd)
		if err != nil || !actual.SameObject(expected) {
			return unix.ESTALE
		}
	}
	current, err := parent.Stat(name)
	if err != nil {
		return err
	}
	expected, err := source.WriteFileInfo(original.File)
	if err != nil || current.Links != 1 || !current.SameRevision(expected) {
		return unix.ESTALE
	}
	if err := mcpFileStillCurrent(original); err != nil {
		return err
	}
	return unix.Renameat(int(from.Fd()), stageName, int(to.Fd()), name)
}
