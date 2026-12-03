package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/fileutils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/quota"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

const (
	finderMCPFileStagePrefix = ".finder-mcp-write-"
	finderMCPFileWriteBytes  = 4 << 20
)

var finderMCPFileWriters = func() [64]chan struct{} {
	var locks [64]chan struct{}
	for i := range locks {
		locks[i] = make(chan struct{}, 1)
	}
	return locks
}()

type finderMCPWriteFileArgs struct {
	Source          string  `json:"source"`
	Path            string  `json:"path"`
	Content         *string `json:"content"`
	Overwrite       bool    `json:"overwrite"`
	ExpectedVersion string  `json:"expected_version"`
	ExpectedHash    string  `json:"expected_hash"`
	Old             *string `json:"old_str"`
	New             *string `json:"new_str"`
	SaveAs          *string `json:"save_as"`
}

func (req finderMCPWriteFileArgs) destination() (string, MCPScope) {
	if req.SaveAs != nil {
		return *req.SaveAs, MCPScopeCreate
	}
	if req.Overwrite || req.Old != nil {
		return req.Path, MCPScopeModify
	}
	return req.Path, MCPScopeCreate
}

func finderMCPMutationParams(raw json.RawMessage, edit bool) (finderMCPWriteFileArgs, *MCPError) {
	var req finderMCPWriteFileArgs
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, mcpInvalidArguments()
	}
	if failure := finderMCPFileDestination(req.Source, req.Path); failure != nil {
		return req, failure
	}
	if edit && (req.Old == nil || *req.Old == "" || req.New == nil) || !edit && req.Content == nil {
		return req, mcpInvalidArguments()
	}
	if req.SaveAs != nil {
		if !edit || req.Overwrite {
			return req, mcpInvalidArguments()
		}
		if failure := finderMCPFileDestination(req.Source, *req.SaveAs); failure != nil {
			return req, failure
		}
		if *req.SaveAs == req.Path {
			return req, finderMCPFileError(fs.ErrExist)
		}
	}
	for _, input := range []*string{req.Content, req.Old, req.New} {
		if input != nil && len(*input) > finderMCPFileWriteBytes {
			return req, finderMCPFileError(errMCPFileLimit)
		}
		if input != nil && strings.IndexByte(*input, 0) >= 0 {
			return req, mcpInvalidArguments()
		}
	}
	if req.ExpectedHash != "" {
		decoded, err := hex.DecodeString(req.ExpectedHash)
		if err != nil || len(decoded) != sha256.Size {
			return req, mcpInvalidArguments()
		}
		req.ExpectedHash = strings.ToLower(req.ExpectedHash)
	}
	if (edit || req.Overwrite) && req.ExpectedVersion == "" && req.ExpectedHash == "" {
		return req, finderMCPFileProblem("INVALID_ARGUMENT", "A complete expected_hash or expected_version is required.", "read_current_file")
	}
	if !edit && !req.Overwrite && (req.ExpectedHash != "" || req.ExpectedVersion != "") {
		return req, finderMCPFileProblem("INVALID_ARGUMENT", "File preconditions require overwrite.", "check_arguments")
	}
	return req, nil
}

func finderMCPAuthorizeMutation(edit bool) func(context.Context, *MCPPrincipal, json.RawMessage) *MCPError {
	return func(_ context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
		req, failure := finderMCPMutationParams(raw, edit)
		if failure != nil {
			return failure
		}
		if edit || req.Overwrite {
			// Comparing text or a guessable hash requires read access to the input.
			if failure := p.RequirePath(MCPScopeRead, req.Source, req.Path); failure != nil {
				return failure
			}
		}
		destination, scope := req.destination()
		return p.RequirePath(scope, req.Source, destination)
	}
}

func finderMCPWriteFile(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	req, failure := finderMCPMutationParams(raw, false)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	return finderMCPCommitFile(ctx, p, req)
}

func finderMCPEditFile(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	req, failure := finderMCPMutationParams(raw, true)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	return finderMCPCommitFile(ctx, p, req)
}

func finderMCPReplacement(ctx context.Context, file *os.File, before fs.FileInfo, req finderMCPWriteFileArgs) (string, *MCPError) {
	version, err := finderMCPFileGeneration(before)
	if err != nil {
		return "", finderMCPFileError(err)
	}
	if req.ExpectedVersion != "" && version != req.ExpectedVersion {
		return "", finderMCPFileError(errMCPFileChanged)
	}
	if req.Old != nil || req.ExpectedHash != "" {
		current, err := finderMCPScanFile(ctx, file, finderMCPMaxFileScanBytes, req.Old != nil)
		if err != nil {
			return "", finderMCPFileError(err)
		}
		if !finderMCPFileStatMatches(before, current.info) || req.ExpectedHash != "" && current.hash != req.ExpectedHash {
			return "", finderMCPFileError(errMCPFileChanged)
		}
		if req.Old != nil {
			return finderMCPReplaceText(current.data, *req.Old, *req.New)
		}
	}
	return *req.Content, nil
}

func finderMCPReplaceText(data []byte, old, replacement string) (string, *MCPError) {
	text := string(data)
	if !utf8.ValidString(text) || strings.IndexByte(text, 0) >= 0 {
		return "", finderMCPFileProblem("UNSUPPORTED", "Only UTF-8 text can be edited.", "check_file_type")
	}
	index := strings.Index(text, old)
	if index == -1 || strings.Contains(text[index+1:], old) {
		return "", finderMCPFileProblem("CONFLICT", "The old text must occur exactly once.", "read_current_file")
	}
	if strings.HasSuffix(text[:index], "\r") && strings.HasPrefix(text[index:], "\n") ||
		strings.HasSuffix(text[:index+len(old)], "\r") && strings.HasPrefix(text[index+len(old):], "\n") {
		return "", finderMCPFileProblem("INVALID_ARGUMENT", "The replacement range divides a CRLF sequence.", "check_arguments")
	}
	if len(text)-len(old)+len(replacement) > finderMCPMaxFileScanBytes {
		return "", finderMCPFileError(errMCPFileLimit)
	}
	return text[:index] + replacement + text[index+len(old):], nil
}

func finderMCPExclusiveFileSource(source string) bool {
	return slices.Contains(settings.Config.MCP.ExclusiveWriteSources, source)
}

func finderMCPUnsupportedFileReplace() *MCPError {
	return finderMCPFileProblem("UNSUPPORTED",
		"Conditional replacement requires a configured exclusive-writer source.", "use_supported_source")
}

func finderMCPCommitFile(ctx context.Context, p *MCPPrincipal, req finderMCPWriteFileArgs) (MCPToolResult, *MCPError) {
	ctx, cancel := context.WithTimeout(ctx, finderMCPFileIOTimeout)
	defer cancel()
	destination, scope := req.destination()
	replace := scope == MCPScopeModify
	if replace {
		if !finderMCPExclusiveFileSource(req.Source) {
			return MCPToolResult{}, finderMCPUnsupportedFileReplace()
		}
		if failure := p.RequirePath(MCPScopeRead, req.Source, req.Path); failure != nil {
			return MCPToolResult{}, failure
		}
	}
	target, failure := finderMCPResolveFile(p, scope, req.Source, destination)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	defer target.parent.Close()

	// Competing writers for the same canonical path hold this lock through
	// version validation and publication, including create-only requests.
	writer := finderMCPFileWriters[crc32.ChecksumIEEE([]byte(target.realPath))%uint32(len(finderMCPFileWriters))]
	select {
	case writer <- struct{}{}:
		defer func() { <-writer }()
	case <-ctx.Done():
		return MCPToolResult{}, finderMCPFileError(ctx.Err())
	}

	var content string
	var prior *os.File
	var before fs.FileInfo
	if !replace {
		if err := finderMCPFileRequireAbsent(target.parent, target.name); err != nil {
			return MCPToolResult{}, finderMCPFileError(err)
		}
	}
	if replace || req.SaveAs != nil {
		input := target
		if req.SaveAs != nil {
			input, failure = finderMCPResolveFile(p, MCPScopeRead, req.Source, req.Path)
			if failure != nil {
				return MCPToolResult{}, failure
			}
			defer input.parent.Close()
			if input.realPath == target.realPath {
				return MCPToolResult{}, finderMCPFileError(fs.ErrExist)
			}
		}
		var err error
		prior, err = finderMCPFileOpenRegular(input.parent, input.name)
		if err != nil {
			return MCPToolResult{}, finderMCPFileError(err)
		}
		defer prior.Close()
		before, err = prior.Stat()
		if err != nil {
			return MCPToolResult{}, finderMCPFileError(err)
		}
		content, failure = finderMCPReplacement(ctx, prior, before, req)
		if failure != nil {
			return MCPToolResult{}, failure
		}
	} else {
		content = *req.Content
	}

	vaultPath, err := state.FinderMCPPrivateFileStaging(req.Source)
	if err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	vault, err := finderMCPFileOpenDirectory(vaultPath)
	if err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	defer vault.Close()

	stageName := finderMCPFileStagePrefix + uuid.NewString()
	stage, err := finderMCPFileCreateStage(vault, stageName)
	if err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	defer stage.Close()
	defer finderMCPFileRemoveStage(vault, stageName)
	if _, err := stage.WriteString(content); err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	if replace {
		if err := finderMCPFilePreserveMetadata(prior, stage, before); err != nil {
			return MCPToolResult{}, finderMCPFileError(err)
		}
	}
	if err := stage.Sync(); err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}

	fresh, failure := p.Reauthorize(ctx)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	current, failure := finderMCPRecheckFileTarget(fresh, scope, req.Source, destination, target)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	defer current.parent.Close()
	byteCount := int64(len(content))
	quotaCtx := quota.UploadContext{
		Principal: fresh.User, SourceName: req.Source, SourcePath: current.index.Path,
		DestIndexPath: current.indexPath, SessionID: stageName, TotalSize: byteCount, HasKnownSize: true,
		HasPriorFileSize: true,
	}
	if replace {
		quotaCtx.PriorFileSize = before.Size()
	}
	if err := checkUploadQuota(quotaCtx); err != nil {
		return MCPToolResult{}, finderMCPFileProblem("QUOTA_EXCEEDED", "The new file exceeds the available quota.", "check_quota")
	}
	defer quota.ReleaseUpload(stageName)

	if err := ctx.Err(); err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	if failure := finderMCPPublishFile(fresh, req, current, vault, stageName, before, quotaCtx); failure != nil {
		return MCPToolResult{}, failure
	}
	if err := current.parent.Sync(); err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	if err := vault.Sync(); err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	current.index.InvalidateRealPathCache(current.indexPath)
	if shouldRefreshIndexAfterPut(req.Source) {
		current.index.RefreshDirectoryAsync(filepath.ToSlash(filepath.Dir(current.indexPath)))
	}
	info, err := stage.Stat()
	if err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	version, err := finderMCPFileGeneration(info)
	if err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	digest := sha256.Sum256([]byte(content))
	hash := hex.EncodeToString(digest[:])
	finderMCPRememberFile(version, &hash, nil)
	return MCPToolResult{StructuredContent: map[string]any{
		"source": req.Source, "path": destination, "version": version,
		"hash": hash, "size": byteCount,
	}}, nil
}

func finderMCPPublishFile(p *MCPPrincipal, req finderMCPWriteFileArgs, target finderMCPFileTarget, vault *os.File, staged string,
	before fs.FileInfo, quotaCtx quota.UploadContext,
) *MCPError {
	busy := func() *MCPError {
		return &MCPError{Code: "CONFLICT", Message: "Another Finder write is committing.", Retryable: true, NextAction: "read_current_file"}
	}
	var err error
	if before != nil {
		destination, scope := req.destination()
		if scope == MCPScopeModify && !finderMCPExclusiveFileSource(req.Source) {
			return finderMCPUnsupportedFileReplace()
		}
		if !state.FinderMutationBarrier.TryLock() {
			return busy()
		}
		defer state.FinderMutationBarrier.Unlock()
		// Grant reauthorization ran outside the lock. Recheck both paths in
		// case Finder moved an ancestor or redirected an alias.
		locked, failure := finderMCPRecheckFileTarget(p, scope, req.Source, destination, target)
		if failure != nil {
			return failure
		}
		defer locked.parent.Close()
		input := locked
		if req.SaveAs != nil {
			input, failure = finderMCPResolveFile(p, MCPScopeRead, req.Source, req.Path)
			if failure != nil {
				return failure
			}
			defer input.parent.Close()
			if input.realPath == locked.realPath {
				return finderMCPFileError(fs.ErrExist)
			}
		} else if failure := p.RequirePath(MCPScopeRead, req.Source, req.Path); failure != nil {
			return failure
		}
		if err := finderMCPVerifyFileSnapshot(input, before); err != nil {
			return finderMCPFileError(err)
		}
		if scope == MCPScopeModify {
			err = finderMCPFileReplace(vault, staged, locked.parent, locked.name)
		} else {
			err = fileutils.RenameExclusiveAt(int(vault.Fd()), staged, int(locked.parent.Fd()), locked.name)
			if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EINVAL) {
				return finderMCPFileError(errMCPFileUnsupported)
			}
		}
	} else {
		if !state.FinderMutationBarrier.TryRLock() {
			return busy()
		}
		defer state.FinderMutationBarrier.RUnlock()
		err = fileutils.RenameExclusiveAt(int(vault.Fd()), staged, int(target.parent.Fd()), target.name)
	}
	if err != nil {
		return finderMCPPublishError(err)
	}
	return finderMCPFileError(commitUploadQuotaAfterMove(quotaCtx))
}

func finderMCPPublishError(err error) *MCPError {
	if errors.Is(err, syscall.EXDEV) {
		return finderMCPFileError(errMCPFileUnsupported)
	}
	if errors.Is(err, syscall.ENOSPC) {
		return finderMCPFileProblem("QUOTA_EXCEEDED", "The destination has insufficient free space.", "check_quota")
	}
	return finderMCPFileError(err)
}

func finderMCPVerifyFileSnapshot(target finderMCPFileTarget, before fs.FileInfo) error {
	file, err := finderMCPFileOpenRegular(target.parent, target.name)
	if errors.Is(err, fs.ErrNotExist) {
		return errMCPFileChanged
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !finderMCPFileStatMatches(before, info) {
		return errMCPFileChanged
	}
	return nil
}

func finderMCPRecheckFileTarget(p *MCPPrincipal, scope MCPScope, source, path string, target finderMCPFileTarget) (finderMCPFileTarget, *MCPError) {
	current, failure := finderMCPResolveFile(p, scope, source, path)
	if failure != nil {
		return finderMCPFileTarget{}, failure
	}
	same, err := finderMCPFileSameDirectory(target.parent, current.parent)
	if err != nil {
		current.parent.Close()
		return finderMCPFileTarget{}, finderMCPFileError(err)
	}
	if !same || target.name != current.name || target.realPath != current.realPath {
		current.parent.Close()
		return finderMCPFileTarget{}, finderMCPFileError(errMCPFileChanged)
	}
	return current, nil
}

func finderMCPFileSameDirectory(first, second *os.File) (bool, error) {
	firstInfo, err := first.Stat()
	if err != nil {
		return false, err
	}
	secondInfo, err := second.Stat()
	if err != nil {
		return false, err
	}
	return firstInfo.IsDir() && secondInfo.IsDir() && os.SameFile(firstInfo, secondInfo), nil
}
