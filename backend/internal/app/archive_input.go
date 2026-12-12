package app

import (
	"path"
	"slices"
	"strings"

	"finder.local/backend/internal/archive"
	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
)

func normalizeArchiveJobItem(acl *policy.Snapshot, kind string, item *jobs.Item) error {
	if item.FromSource == "" || item.ToSource == "" || !archivePath(item.ToPath, kind == "extract" && item.ExistingDirectory) {
		return errJobInput
	}
	if item.TrashID != "" || item.ExistingDirectory && (kind != "extract" || item.ConflictPolicy != "") || item.Tag != "" || item.Alias != "" || item.Enabled != nil || item.Size != nil ||
		item.ConflictPolicy != "" && item.ConflictPolicy != "keepBoth" && item.ConflictPolicy != "skip" {
		return errJobInput
	}
	switch kind {
	case "archive":
		format := archive.Format(item.ToPath)
		if item.ArchiveFormat == "" {
			item.ArchiveFormat = format
		}
		if (item.ArchiveFormat != archive.ZIP && item.ArchiveFormat != archive.TGZ) ||
			format != item.ArchiveFormat || len(item.Paths) == 0 || len(item.Paths) > 10000 ||
			item.Directory != nil && *item.Directory {
			return errJobInput
		}
		item.Paths = slices.Clone(item.Paths)
		for i, selected := range item.Paths {
			if !archivePath(selected, false) {
				return errJobInput
			}
			canonical, err := acl.Resolve(item.FromSource, selected, policy.View|policy.Download)
			if err != nil {
				return errForbidden
			}
			item.Paths[i] = canonical
		}
		if item.FromPath == "" {
			item.FromPath = archiveBase(item.Paths)
		} else {
			if !archivePath(item.FromPath, true) {
				return errJobInput
			}
			anchor, err := acl.Resolve(item.FromSource, item.FromPath, policy.View)
			if err != nil {
				return errForbidden
			}
			item.FromPath = anchor
		}
	case "extract":
		if len(item.Paths) != 0 || item.ArchiveFormat != "" || !archivePath(item.FromPath, false) ||
			archive.Format(item.FromPath) == "" || item.Directory != nil && !*item.Directory {
			return errJobInput
		}
		canonical, err := acl.Resolve(item.FromSource, item.FromPath, policy.View|policy.Download)
		if err != nil {
			return errForbidden
		}
		item.FromPath = canonical
	default:
		return errJobInput
	}
	to, err := acl.Resolve(item.ToSource, item.ToPath, policy.View|policy.Create)
	if err != nil {
		return errForbidden
	}
	item.ToPath = to
	return validateCanonicalArchiveJobItem(acl, kind, *item)
}

func validateCanonicalArchiveJobItem(acl *policy.Snapshot, kind string, item jobs.Item) error {
	if !archivePath(item.ToPath, kind == "extract" && item.ExistingDirectory) || !archivePath(item.FromPath, kind == "archive") {
		return errJobInput
	}
	client, err := acl.ClientPath(item.ToSource, item.ToPath)
	if err != nil || !jobPathAllowed(acl, item.ToSource, item.ToPath, policy.View|policy.Create) ||
		!item.ExistingDirectory && (client == "/" || !jobPathAllowed(acl, item.ToSource, path.Dir(item.ToPath), policy.View)) {
		return errForbidden
	}
	if kind == "extract" {
		if !jobPathAllowed(acl, item.FromSource, item.FromPath, policy.View|policy.Download) {
			return errForbidden
		}
		if item.FromSource == item.ToSource && (archiveWithin(item.ToPath, item.FromPath) || !item.ExistingDirectory && archiveWithin(item.FromPath, item.ToPath)) {
			return errJobInput
		}
		return nil
	}
	if len(item.Paths) == 0 || !jobPathAllowed(acl, item.FromSource, item.FromPath, policy.View) {
		return errForbidden
	}
	for _, name := range item.Paths {
		if !archivePath(name, false) || !jobPathAllowed(acl, item.FromSource, name, policy.View|policy.Download) {
			return errForbidden
		}
		// Prevent keep-both from publishing inside an input tree as well.
		if item.FromSource == item.ToSource && (archiveWithin(item.ToPath, name) || archiveWithin(name, item.ToPath)) {
			return errJobInput
		}
	}
	return nil
}

func archivePath(name string, root bool) bool {
	canonical, err := policy.CanonicalPath(name)
	return err == nil && canonical == name && (root || name != "/")
}

func archiveWithin(name, root string) bool {
	return name == root || strings.HasPrefix(name, strings.TrimSuffix(root, "/")+"/")
}

func archiveBase(names []string) string {
	base := path.Dir(names[0])
	for _, name := range names[1:] {
		for !archiveWithin(path.Dir(name), base) {
			base = path.Dir(base)
		}
	}
	return base
}

func archiveSelections(names []string) []archive.Selection {
	ordered := slices.Clone(names)
	slices.Sort(ordered)
	base := archiveBase(names)
	roots := make([]archive.Selection, 0, len(ordered))
	selected := make(map[string]bool, len(ordered))
	for _, name := range ordered {
		if selected[name] {
			continue
		}
		covered := false
		for parent := path.Dir(name); parent != "/"; parent = path.Dir(parent) {
			if selected[parent] {
				covered = true
				break
			}
		}
		if !covered {
			selected[name] = true
			roots = append(roots, archive.Selection{Path: name, Name: strings.TrimPrefix(name, strings.TrimSuffix(base, "/")+"/")})
		}
	}
	return roots
}

func archiveJobPaths(task jobs.Task) []jobPath {
	item := task.Item
	if task.Undo != nil {
		item = task.Undo.Item
	}
	target := path.Dir(item.ToPath)
	if item.ExistingDirectory {
		target = item.ToPath
	}
	paths := []jobPath{{item.ToSource, target}}
	if task.Undo != nil {
		return paths
	}
	if task.Kind == "extract" {
		return append(paths, jobPath{item.FromSource, item.FromPath})
	}
	for _, name := range item.Paths {
		paths = append(paths, jobPath{item.FromSource, name})
	}
	return paths
}
