package web

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	findererrors "github.com/gtsteffaniak/filebrowser/backend/internal/errors"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
)

type finderMCPFileTarget struct {
	index     *indexing.Index
	indexPath string
	realPath  string
	parent    *os.File
	name      string
}

func finderMCPValidFilePart(value string) bool {
	return value != "" && value != "." && value != ".." && utf8.ValidString(value) &&
		!strings.ContainsAny(value, "/\\\x00")
}

func finderMCPFileDestination(source, path string) *MCPError {
	if !finderMCPValidFilePart(source) || !strings.HasPrefix(path, "/") {
		return finderMCPInvalidFilePath()
	}
	for _, part := range strings.Split(path[1:], "/") {
		if !finderMCPValidFilePart(part) || strings.HasPrefix(part, finderMCPFileStagePrefix) {
			return finderMCPInvalidFilePath()
		}
	}
	return nil
}

func finderMCPInvalidFilePath() *MCPError {
	return &MCPError{Code: "PATH_INVALID", Message: "Supply a file path relative to the source root.", NextAction: "check_path"}
}

func finderMCPResolveFile(p *MCPPrincipal, scope MCPScope, source, path string) (finderMCPFileTarget, *MCPError) {
	if problem := finderMCPFileDestination(source, path); problem != nil {
		return finderMCPFileTarget{}, problem
	}
	idx, realPath, problem := p.mcpAuthorizedPath(scope, source, path)
	if problem != nil {
		return finderMCPFileTarget{}, problem
	}
	bound, err := p.User.GetScopeForSourceName(source)
	if err != nil {
		return finderMCPFileTarget{}, finderMCPFileError(fs.ErrPermission)
	}
	absRoot, err := filepath.Abs(idx.Path)
	if err != nil {
		return finderMCPFileTarget{}, finderMCPFileError(err)
	}
	root, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return finderMCPFileTarget{}, finderMCPFileError(state.ErrFinderOffline)
	}
	scopeRoot, err := filepath.EvalSymlinks(utils.JoinUnderSourceRoot(root, bound))
	if err != nil {
		return finderMCPFileTarget{}, finderMCPFileError(err)
	}
	scopedRel, err := filepath.Rel(root, scopeRoot)
	if err != nil || !filepath.IsLocal(scopedRel) {
		return finderMCPFileTarget{}, finderMCPFileError(fs.ErrPermission)
	}
	requested := utils.JoinScopedIndexPath(bound, path)
	if scope == MCPScopeCreate {
		entry, err := idx.GetRealPathForRemoval(bound, requested)
		if err != nil {
			return finderMCPFileTarget{}, finderMCPFileError(err)
		}
		if entry != realPath {
			return finderMCPFileTarget{}, finderMCPFileError(fs.ErrExist)
		}
	}
	rel, err := filepath.Rel(scopeRoot, realPath)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return finderMCPFileTarget{}, finderMCPFileError(fs.ErrPermission)
	}
	resolvedPath := "/" + filepath.ToSlash(rel)
	if problem := finderMCPFileDestination(source, resolvedPath); problem != nil {
		return finderMCPFileTarget{}, problem
	}
	indexPath := "/" + filepath.ToSlash(filepath.Join(scopedRel, rel))
	parent, err := finderMCPFileOpenDirectory(filepath.Dir(realPath))
	if err != nil {
		return finderMCPFileTarget{}, finderMCPFileError(err)
	}
	return finderMCPFileTarget{index: idx, indexPath: indexPath, realPath: realPath, parent: parent, name: filepath.Base(realPath)}, nil
}

// finderMCPOpenFile gives browse and download a descriptor for an authorized
// regular file. It is the caller's responsibility to close it.
func finderMCPOpenFile(p *MCPPrincipal, scope MCPScope, source, path string) (*os.File, *MCPError) {
	target, problem := finderMCPResolveFile(p, scope, source, path)
	if problem != nil {
		return nil, problem
	}
	defer target.parent.Close()
	file, err := finderMCPFileOpenRegular(target.parent, target.name)
	if err != nil {
		return nil, finderMCPFileError(err)
	}
	return file, nil
}

func finderMCPFileProblem(code, message, action string) *MCPError {
	return &MCPError{Code: code, Message: message, NextAction: action}
}

func finderMCPFileError(err error) *MCPError {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errMCPFileChanged), errors.Is(err, fs.ErrExist):
		return finderMCPFileProblem("CONFLICT", "The destination exists or the file has changed.", "read_current_file")
	case errors.Is(err, findererrors.ErrPathEscapesScope), errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.ELOOP):
		return finderMCPFileProblem("PERMISSION_DENIED", "File access is outside your current authorization.", "check_permissions")
	case errors.Is(err, state.ErrFinderOffline):
		return finderMCPFileProblem("SOURCE_OFFLINE", "The source is unavailable.", "check_source")
	case errors.Is(err, fs.ErrNotExist):
		return finderMCPFileProblem("NOT_FOUND", "The file or its parent does not exist.", "check_path")
	case errors.Is(err, errMCPFileUnsupported):
		return finderMCPFileProblem("UNSUPPORTED", "This file type or operation is unsupported.", "check_file_type")
	case errors.Is(err, errMCPFileLimit), errors.Is(err, context.DeadlineExceeded):
		return finderMCPFileProblem("LIMIT_EXCEEDED", "The file operation exceeded its byte or time limit.", "reduce_request")
	default:
		return finderMCPFileProblem("INTERNAL_ERROR", "The file operation could not be completed.", "check_source")
	}
}
