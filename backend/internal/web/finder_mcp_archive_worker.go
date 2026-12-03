package web

import (
	"archive/tar"
	"archive/zip"
	"compress/flate"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/fileutils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/archiveencoding"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

const finderArchiveGiB = 1 << 30

func finderArchiveByteLimit(strict bool) int64 {
	gb := settings.Config.Server.MaxArchiveSizeGB
	if strict && gb <= 0 {
		gb = 20
	}
	if gb <= 0 {
		return 0
	}
	if gb > math.MaxInt64/finderArchiveGiB {
		return math.MaxInt64
	}
	return gb * finderArchiveGiB
}

type finderArchiveOutput struct {
	ctx       context.Context
	writer    io.Writer
	remaining int64
}

func (w *finderArchiveOutput) Write(buf []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if w.remaining < int64(len(buf)) {
		return 0, errFinderArchiveLimit
	}
	n, err := w.writer.Write(buf)
	w.remaining -= int64(n)
	return n, err
}

func executeFinderArchiveJob(ctx context.Context, u *users.User, kind string, t state.CopyTarget, stage, session string) error {
	from := indexing.GetIndex(t.FromSource)
	scope, err := u.GetScopeForSourceName(t.FromSource)
	if from == nil || err != nil {
		return state.ErrFinderPermission
	}
	strict := t.ConflictPolicy != ""
	limit := finderArchiveByteLimit(strict)
	source := finderArchiveSource{ctx: ctx, user: u, index: from, source: t.FromSource, scope: scope}
	if strict {
		if err := checkFinderArchivePlacement(source, kind, t); err != nil {
			return err
		}
	}
	if kind == "archive" {
		return finderArchiveJobFailure(buildFinderArchive(source, t, stage, limit, strict))
	}
	if strict {
		return finderArchiveJobFailure(buildFinderExtraction(source, t, stage, session, limit))
	}
	return buildLegacyFinderExtraction(source, t, stage, limit)
}

func checkFinderArchivePlacement(source finderArchiveSource, kind string, t state.CopyTarget) error {
	dst := indexing.GetIndex(t.ToSource)
	scope, err := source.user.GetScopeForSourceName(t.ToSource)
	if dst == nil || err != nil {
		return state.ErrFinderPermission
	}
	output, err := dst.GetRealPathForRemoval(scope, utils.JoinScopedIndexPath(scope, t.ToPath))
	if err != nil {
		return state.ErrFinderPermission
	}
	inputs := t.Paths
	if kind == "extract" {
		inputs = []string{t.FromPath}
	}
	for _, relative := range inputs {
		if err := source.authorize(relative); err != nil {
			return err
		}
		input, err := source.index.GetRealPathForRemoval(source.scope, utils.JoinScopedIndexPath(source.scope, relative))
		if err != nil {
			return state.ErrFinderPermission
		}
		if finderArchivePathsOverlap(input, output) {
			return state.ErrFinderPath
		}
	}
	return nil
}

func buildFinderArchive(source finderArchiveSource, t state.CopyTarget, stage string, limit int64, strict bool) (result error) {
	format := t.ArchiveFormat
	if format == "" {
		format = "zip"
	}
	if format != "zip" && format != "tar.gz" {
		return &state.JobFailure{Code: http.StatusBadRequest, Message: "請選擇 ZIP 或 TAR.GZ 封存。"}
	}
	d := &Context{User: source.user, Ctx: source.ctx}
	var scopedPaths []string
	if !strict {
		scopedPaths = make([]string, 0, len(t.Paths))
		for _, p := range t.Paths {
			full := utils.JoinScopedIndexPath(source.scope, p)
			if _, _, err := source.index.GetRealPathScoped(source.scope, full); err != nil {
				return state.ErrFinderPermission
			}
			scopedPaths = append(scopedPaths, full)
		}
		if limit > 0 {
			size, err := computeArchiveSize(t.FromSource, scopedPaths, d)
			if err != nil {
				return err
			}
			if size > limit {
				return errFinderArchiveLimit
			}
		}
	}
	file, err := os.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	defer func() {
		result = errors.Join(result, file.Close())
		if result != nil {
			result = errors.Join(result, os.Remove(stage))
		}
	}()
	output := &finderArchiveOutput{ctx: source.ctx, writer: file, remaining: math.MaxInt64}
	if strict {
		output.remaining = limit
		err = writeFinderMCPArchive(source, output, format, t.Paths, limit)
	} else if format == "tar.gz" {
		err = createTarGz(d, t.FromSource, output, scopedPaths...)
	} else {
		err = createZip(d, t.FromSource, output, scopedPaths...)
	}
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if strict {
		return syncFinderArchiveDirectory(filepath.Dir(stage))
	}
	return nil
}

func finderExtractionFormat(name string) string {
	name = strings.ToLower(name)
	switch {
	case strings.HasSuffix(name, ".zip"):
		return "zip"
	case strings.HasSuffix(name, ".tar.gz"), strings.HasSuffix(name, ".tgz"):
		return "tar.gz"
	}
	return ""
}

func buildFinderExtraction(source finderArchiveSource, t state.CopyTarget, stage, session string, limit int64) error {
	dst := indexing.GetIndex(t.ToSource)
	dstScope, err := source.user.GetScopeForSourceName(t.ToSource)
	if dst == nil || err != nil {
		return state.ErrFinderPermission
	}
	perms, err := source.user.FilePermsForSourceName(t.ToSource)
	if err != nil || !perms.Create || dst.Config.ReadOnly {
		return state.ErrFinderPermission
	}
	return source.withParent(t.FromPath, func(root *os.Root, name string, info os.FileInfo) error {
		if !info.Mode().IsRegular() {
			return errFinderArchiveUnsafe
		}
		if info.Size() > limit {
			return errFinderArchiveLimit
		}
		input, err := openFinderArchiveChild(root, name, info)
		if err != nil {
			return err
		}
		defer input.Close()
		// The staging reservation is provisional. Publication reserves again for
		// the actual paths after a rename, merge or skip decision.
		stagingSession := session + "/extract-staging"
		defer state.ReleaseQuota(stagingSession)
		reserved := make(map[string]int64)
		x := finderArchiveExtraction{
			ctx: source.ctx, stage: stage, remaining: limit, entries: make(map[string]finderArchiveEntry),
			authorize: func(relative string) error {
				logical := path.Join(t.ToPath, relative)
				if err := state.AuthorizeFinderJobPath(source.ctx, "create-staged", t.ToSource, logical); err != nil {
					return err
				}
				full := utils.JoinScopedIndexPath(dstScope, logical)
				if !state.AccessPermitted(dst.Path, utils.IndexPathFromNormalized(full, true), source.user.Username) {
					return state.ErrFinderPermission
				}
				return nil
			},
			reserve: func(relative string, size int64) error {
				full := utils.JoinScopedIndexPath(dstScope, path.Join(t.ToPath, relative))
				checks := state.BuildReserveChecks(source.user, t.ToSource, dst.Path, full, "", 0, size)
				for i := range checks {
					checks[i].DeltaBytes += reserved[checks[i].QuotaID]
				}
				if err := state.ReserveQuota(stagingSession, checks); err != nil {
					return state.ErrFinderQuota
				}
				for _, check := range checks {
					reserved[check.QuotaID] = check.DeltaBytes
				}
				return nil
			},
		}
		return x.extract(input, info.Size(), finderExtractionFormat(t.FromPath))
	})
}

func (x *finderArchiveExtraction) extract(input *os.File, size int64, format string) (result error) {
	if err := os.Mkdir(x.stage, fileutils.EffectiveDirPerm()); err != nil {
		return err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, os.RemoveAll(x.stage))
		}
	}()
	source := io.NewSectionReader(input, 0, size)
	switch format {
	case "zip":
		result = x.zip(source, size)
	case "tar.gz":
		result = x.tarGz(source, size)
	default:
		return &state.JobFailure{Code: http.StatusBadRequest, Message: "請選擇 ZIP 或 TAR.GZ 封存。"}
	}
	if result != nil {
		return result
	}
	// The job marks this tree ready in SQLite after this call returns. Flush
	// directory entries as well as file bytes before exposing that receipt.
	for relative, entry := range x.entries {
		if err := x.ctx.Err(); err != nil {
			return err
		}
		if entry.directory {
			if err := syncFinderArchiveDirectory(filepath.Join(x.stage, filepath.FromSlash(relative))); err != nil {
				return err
			}
		}
	}
	if err := syncFinderArchiveDirectory(x.stage); err != nil {
		return err
	}
	return syncFinderArchiveDirectory(filepath.Dir(x.stage))
}

func syncFinderArchiveDirectory(location string) error {
	directory, err := os.Open(location)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

func buildLegacyFinderExtraction(source finderArchiveSource, t state.CopyTarget, stage string, limit int64) (result error) {
	real, _, err := source.index.GetRealPathScoped(source.scope, utils.JoinScopedIndexPath(source.scope, t.FromPath))
	if err != nil {
		return state.ErrFinderPermission
	}
	info, err := os.Stat(real)
	if err != nil {
		return err
	}
	if limit > 0 && info.Size() > limit {
		return finderArchiveJobFailure(errFinderArchiveLimit)
	}
	dst := indexing.GetIndex(t.ToSource)
	dstScope, err := source.user.GetScopeForSourceName(t.ToSource)
	if dst == nil || err != nil {
		return state.ErrFinderPermission
	}
	perms, err := source.user.FilePermsForSourceName(t.ToSource)
	if err != nil {
		return state.ErrFinderPermission
	}
	if err := os.Mkdir(stage, 0755); err != nil {
		return err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, os.RemoveAll(stage))
		}
	}()
	policy := &extractAccessPolicy{idx: dst, destRealRoot: stage, destIndexPrefix: utils.JoinScopedIndexPath(dstScope, t.ToPath), username: source.user.Username, perms: perms}
	switch finderExtractionFormat(t.FromPath) {
	case "zip":
		err = extractZipWithEncoding(real, stage, "", policy)
	case "tar.gz":
		err = extractTarGz(real, stage, policy)
	default:
		return &state.JobFailure{Code: http.StatusBadRequest, Message: "請選擇 ZIP 或 TAR.GZ 封存。"}
	}
	if errors.Is(err, errExtractAccessDenied) {
		return state.ErrFinderPermission
	}
	if err != nil {
		return &state.JobFailure{Code: http.StatusUnprocessableEntity, Message: fmt.Sprintf("無法解開封存「%s」，請核對檔案格式及內容。", info.Name())}
	}
	return nil
}

func finderArchiveJobFailure(err error) error {
	var invalidDeflate flate.CorruptInputError
	switch {
	case errors.Is(err, errFinderArchiveLimit):
		return &state.JobFailure{Code: http.StatusRequestEntityTooLarge, Message: "封存超過伺服器允許的處理上限。"}
	case errors.Is(err, errFinderArchiveUnsafe), errors.Is(err, zip.ErrInsecurePath), errors.Is(err, tar.ErrInsecurePath),
		errors.Is(err, zip.ErrFormat), errors.Is(err, zip.ErrChecksum), errors.Is(err, zip.ErrAlgorithm),
		errors.Is(err, tar.ErrHeader), errors.Is(err, gzip.ErrHeader), errors.Is(err, gzip.ErrChecksum),
		errors.Is(err, archiveencoding.ErrEncoding), errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &invalidDeflate):
		return &state.JobFailure{Code: state.FinderJobArchiveUnsafeCode, Message: "封存內容危險、無效或已損毀。"}
	case errors.Is(err, syscall.EDQUOT):
		return state.ErrFinderQuota
	default:
		return err
	}
}
