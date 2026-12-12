package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"path"
	"strings"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
)

type mcpJobArgs struct {
	RequestID      string        `json:"request_id"`
	Source         string        `json:"source"`
	Path           string        `json:"path"`
	Recursive      bool          `json:"recursive"`
	Items          []mcpJobInput `json:"items"`
	Conflict       string        `json:"on_conflict"`
	Paths          []string      `json:"paths"`
	Destination    string        `json:"dest_path"`
	Format         string        `json:"format"`
	Archive        string        `json:"archive_path"`
	Permanent      bool          `json:"permanent"`
	DryRun         bool          `json:"dry_run"`
	ConfirmationID string        `json:"confirmation_id"`
}

type mcpJobInput struct {
	Source     string `json:"source"`
	Path       string `json:"path"`
	FromSource string `json:"from_source"`
	FromPath   string `json:"from_path"`
	ToSource   string `json:"to_source"`
	ToPath     string `json:"to_path"`
	TrashID    string `json:"trash_id"`
	RestoreTo  string `json:"restore_to"`
}

func decodeMCPJobArgs(args map[string]any, target any) error {
	raw, err := json.Marshal(args)
	if err != nil {
		return errJobInput
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return errJobInput
	}
	return nil
}

func (a *App) runMCPJob(tool string) func(context.Context, mcpGrant, map[string]any) (map[string]any, error) {
	return func(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
		var input mcpJobArgs
		if err := decodeMCPJobArgs(args, &input); err != nil {
			return nil, mcpJobError(err)
		}
		request, scopes, err := input.jobRequest(tool)
		if err != nil {
			return nil, mcpJobError(err)
		}
		if input.DryRun {
			if tool != "delete_item" || input.ConfirmationID != "" {
				return nil, mcpJobError(errJobInput)
			}
			if input.Permanent {
				return a.previewMCPPurge(ctx, grant, request.Items)
			}
			result, err := a.previewMCPTrash(ctx, grant, request.Items)
			return result, mcpJobError(err)
		}
		var mkdirID string
		res, err := a.mcpJobWrite(ctx, grant, input.RequestID, tool, args, scopes,
			func(tx *sql.Tx, live mcpGrant, acl *policy.Snapshot) (string, map[string]any, error) {
				if request.Kind == "purge" {
					if err := a.consumeMCPPurge(ctx, tx, live, acl, input.ConfirmationID, request.Items); err != nil {
						return "", nil, err
					}
				}
				if request.Kind == "mkdir" && input.Recursive {
					var err error
					request.Items, err = a.mcpMkdirParents(acl, input.Source, input.Path)
					if err != nil {
						return "", nil, err
					}
				}
				if input.Conflict == "overwrite" {
					for _, item := range request.Items {
						if !mcpJobOverwritePath(acl, item.ToSource, item.ToPath) {
							return "", nil, errForbidden
						}
					}
				}
				jobID, err := a.insertMCPJob(ctx, tx, live, acl, request, scopes)
				if err != nil {
					return "", nil, err
				}
				if request.Kind == "mkdir" {
					return jobID, map[string]any{"source": input.Source, "path": input.Path}, nil
				}
				return jobID, map[string]any{"job_id": jobID, "state": "queued"}, nil
			}, &mkdirID)
		if err == nil && request.Kind == "mkdir" {
			err = a.waitMCPDirectory(ctx, grant, mkdirID)
		}
		return res, mcpJobError(err)
	}
}

func (input mcpJobArgs) jobRequest(tool string) (jobs.Request, []string, error) {
	request := jobs.Request{RequestID: jobs.NewID()}
	scopes := []string{mcpJobRead}
	if len(input.Items) > 1000 || input.ConfirmationID != "" && (!input.Permanent || tool != "delete_item") {
		return request, scopes, errJobInput
	}
	var conflict string
	switch input.Conflict {
	case "rename":
		conflict = "keepBoth"
	case "overwrite":
		conflict = "replace"
	case "", "skip", "merge":
		conflict = input.Conflict
	default:
		return request, scopes, errJobInput
	}
	switch tool {
	case "create_directory":
		request.Kind = "mkdir"
		request.Items = []jobs.Item{{ToSource: input.Source, ToPath: input.Path}}
		scopes = append(scopes, mcpJobCreate)
	case "move_item", "copy_item":
		request.Kind = strings.TrimSuffix(tool, "_item")
		scopes = append(scopes, mcpJobCreate)
		if request.Kind == "move" || conflict == "replace" {
			scopes = append(scopes, mcpJobDelete)
		}
		if conflict == "replace" {
			scopes = append(scopes, mcpJobModify)
		}
		for _, item := range input.Items {
			if item.Source != "" || item.Path != "" || item.TrashID != "" || item.RestoreTo != "" {
				return request, scopes, errJobInput
			}
			request.Items = append(request.Items, jobs.Item{FromSource: item.FromSource, FromPath: item.FromPath,
				ToSource: item.ToSource, ToPath: item.ToPath, Options: jobs.Options{ConflictPolicy: conflict}})
		}
	case "delete_item":
		request.Kind = "trash"
		if input.Permanent {
			request.Kind, request.Confirmed = "purge", true
			scopes = append(scopes, mcpJobPurge)
		} else {
			scopes = append(scopes, mcpJobDelete)
		}
		for _, item := range input.Items {
			expected := mcpJobInput{Source: item.Source, Path: item.Path}
			if input.Permanent {
				expected = mcpJobInput{TrashID: item.TrashID}
			}
			if item != expected || input.Permanent && item.TrashID == "" ||
				!input.Permanent && (item.Source == "" || !jobRequestDisplayPath(item.Path)) {
				return request, scopes, errJobInput
			}
			request.Items = append(request.Items, jobs.Item{FromSource: item.Source, FromPath: item.Path,
				Options: jobs.Options{TrashID: item.TrashID}})
		}
	case "restore_item":
		request.Kind = "restore"
		scopes = append(scopes, mcpJobCreate)
		for _, item := range input.Items {
			if item != (mcpJobInput{TrashID: item.TrashID, RestoreTo: item.RestoreTo}) || item.TrashID == "" ||
				item.RestoreTo != "" && !jobRequestDisplayPath(item.RestoreTo) {
				return request, scopes, errJobInput
			}
			request.Items = append(request.Items, jobs.Item{ToPath: item.RestoreTo, Options: jobs.Options{TrashID: item.TrashID}})
		}
	case "compress_items", "extract_archive":
		if conflict != "" && conflict != "keepBoth" && conflict != "skip" {
			return request, scopes, errJobInput
		}
		request.Kind = "archive"
		target := jobs.Item{FromSource: input.Source, FromPath: input.Archive, ToSource: input.Source,
			ToPath: input.Destination, Options: jobs.Options{Paths: input.Paths, ArchiveFormat: input.Format, ConflictPolicy: conflict}}
		if tool == "extract_archive" {
			request.Kind = "extract"
		} else if input.Format != "zip" && input.Format != "tar.gz" {
			return request, scopes, errJobInput
		}
		request.Items = []jobs.Item{target}
		scopes = append(scopes, mcpJobCreate)
	case "trigger_reindex":
		request.Kind = "reindex"
		request.Items = []jobs.Item{{FromSource: input.Source, FromPath: input.Path}}
		scopes = append(scopes, mcpJobAdmin)
	default:
		return request, scopes, errJobKind
	}
	if len(request.Items) == 0 {
		return request, scopes, errJobInput
	}
	return request, scopes, nil
}

type mcpJobWriteFunc func(*sql.Tx, mcpGrant, *policy.Snapshot) (string, map[string]any, error)

func mcpJobReceiptDomain(tool, jobID string) string {
	return "job-receipt/" + tool + "/" + jobID
}

func (a *App) mcpJobWrite(ctx context.Context, grant mcpGrant, requestID, tool string, args map[string]any,
	scopes []string, apply mcpJobWriteFunc, jobID *string,
) (map[string]any, error) {
	id, err := jobs.CanonicalID(requestID)
	if err != nil || id != requestID {
		return nil, errJobInput
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return nil, errJobInput
	}
	hash := sha256.Sum256(append([]byte(tool+"\x00"), encoded...))
	var result map[string]any
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		live, err := a.mcpJobGrant(ctx, tx, grant.ID, grant.Actor.UserID, scopes)
		if err != nil {
			return err
		}
		acl, err := a.policy.SnapshotTx(ctx, tx, live.Actor)
		if err != nil {
			return err
		}
		var previousHash, sealed []byte
		err = tx.QueryRowContext(ctx, `SELECT request_hash,job_id,result FROM finder_mcp_job_requests
			WHERE owner_id=? AND grant_id=? AND request_id=?`, live.Actor.UserID, live.ID, id).Scan(&previousHash, jobID, &sealed)
		switch {
		case err == nil:
			job, items, err := readWorkspaceOwnedJob(ctx, tx, acl, live.Actor.UserID, *jobID)
			if err != nil {
				return err
			}
			if !bytes.Equal(hash[:], previousHash) {
				return errJobPayload
			}
			domain := mcpJobReceiptDomain(tool, *jobID)
			result, err = a.mcpOpenRequestResult(live.Actor.UserID, live.ID, id, domain, hash[:], sealed)
			if err != nil {
				return err
			}
			if tool == "control_job" {
				return a.reauthorizeMCPJobControl(ctx, tx, acl, live, job, result)
			}
			return authorizeMCPJobReceipt(acl, job.Kind, items)
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		*jobID, result, err = apply(tx, live, acl)
		if err != nil {
			return err
		}
		domain := mcpJobReceiptDomain(tool, *jobID)
		sealed, err = a.mcpSealRequestResult(live.Actor.UserID, live.ID, id, domain, hash[:], result)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO finder_mcp_job_requests(owner_id,grant_id,request_id,request_hash,job_id,result)
			VALUES(?,?,?,?,?,?)`, live.Actor.UserID, live.ID, id, hash[:], *jobID, sealed)
		return err
	})
	if err == nil {
		a.wakeJobs()
	}
	return result, err
}

func (a *App) insertMCPJob(ctx context.Context, tx *sql.Tx, grant mcpGrant, acl *policy.Snapshot, input jobs.Request, scopes []string) (string, error) {
	request, hash, err := jobRequestHash(input)
	if err != nil {
		return "", err
	}
	jobID, err := a.insertJob(ctx, tx, grant.Actor, acl, request, hash[:])
	if err != nil {
		return "", err
	}
	return jobID, a.bindMCPJob(ctx, tx, jobID, grant, scopes)
}

func (a *App) mcpMkdirParents(acl *policy.Snapshot, sourceName, target string) ([]jobs.Item, error) {
	if !jobRequestDisplayPath(target) {
		return nil, errJobInput
	}
	disk := a.sources[sourceName]
	if disk == nil {
		return nil, errNotFound
	}
	parts := strings.Split(strings.TrimPrefix(target, "/"), "/")
	items := make([]jobs.Item, 0, len(parts))
	client := "/"
	for _, part := range parts {
		client = path.Join(client, part)
		canonical, err := acl.Resolve(sourceName, client, policy.View)
		if err != nil {
			return nil, errForbidden
		}
		if len(items) == 0 {
			meta, err := disk.StatRead(searchSourceRelative(canonical))
			if err == nil && !meta.Mode.IsDir() {
				return nil, errConflict
			}
			if err == nil && client != target {
				continue
			}
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, browseFileError(err)
			}
		}
		items = append(items, jobs.Item{ToSource: sourceName, ToPath: client, Options: jobs.Options{ExistingDirectory: true}})
	}
	return items, nil
}

func (a *App) waitMCPDirectory(ctx context.Context, grant mcpGrant, jobID string) error {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		status, err := a.mcpJobResource(ctx, grant, jobID)
		if err != nil {
			return err
		}
		switch status["state"] {
		case "completed":
			return nil
		case "failed", "cancelled":
			return errJobState
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (a *App) previewMCPTrash(ctx context.Context, grant mcpGrant, items []jobs.Item) (map[string]any, error) {
	live, err := a.mcpJobGrant(ctx, nil, grant.ID, grant.Actor.UserID, []string{mcpJobRead, mcpJobDelete})
	if err != nil {
		return nil, err
	}
	acl, err := a.policy.Snapshot(ctx, live.Actor)
	if err != nil {
		return nil, err
	}
	result := make([]map[string]any, 0, len(items))
	var size int64
	for _, item := range items {
		canonical, err := acl.Resolve(item.FromSource, item.FromPath, policy.View|policy.Delete)
		if err != nil || !jobPathAllowed(acl, item.FromSource, canonical, policy.View|policy.Delete) {
			return nil, errForbidden
		}
		info, err := a.sources[item.FromSource].StatRead(searchSourceRelative(canonical))
		if err != nil {
			return nil, browseFileError(err)
		}
		var shares int
		err = a.db.Reader.QueryRowContext(ctx, `SELECT count(*) FROM shares s
			WHERE s.user_id=? AND s.source=? AND (s.path=? OR instr(s.path,? || '/')=1)
			AND (s.expire=0 OR s.expire>?) AND NOT EXISTS (SELECT 1 FROM finder_disabled_shares d WHERE d.hash=s.hash)`,
			live.Actor.UserID, item.FromSource, canonical, canonical, a.clock().Unix()).Scan(&shares)
		if err != nil {
			return nil, err
		}
		if info.Size <= math.MaxInt64-size {
			size += info.Size
		}
		result = append(result, map[string]any{"source": item.FromSource, "path": item.FromPath, "size": info.Size, "shares": shares})
	}
	return map[string]any{"items": result, "count": len(result), "size": size}, nil
}
