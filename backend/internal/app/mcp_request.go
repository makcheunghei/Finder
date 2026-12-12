package app

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/store"
)

type mcpRequestRecord struct {
	owner, grantID, id, tool string
	hash                     [sha256.Size]byte
	projection               [sha256.Size]byte
}

func mcpDelegatedRequest(tool string) bool {
	switch tool {
	case "set_access_rule", "trigger_reindex", "create_directory", "move_item", "copy_item",
		"delete_item", "restore_item", "compress_items", "extract_archive", "control_job":
		return true
	default:
		return false
	}
}

func (a *App) mcpRequestProjection(ctx context.Context, g mcpGrant, args map[string]any) ([sha256.Size]byte, error) {
	var sources []string
	collect := func(item map[string]any) {
		for _, key := range []string{"source", "from_source", "to_source"} {
			if name, _ := item[key].(string); name != "" {
				sources = append(sources, name)
			}
		}
	}
	collect(args)
	if items, ok := args["items"].([]any); ok {
		for _, item := range items {
			object, _ := item.(map[string]any)
			collect(object)
		}
	}
	if len(sources) == 0 {
		return sha256.Sum256(nil), nil
	}
	acl, err := a.policy.Snapshot(ctx, g.Actor)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	projection := make(map[string]string)
	for _, name := range sources {
		root, _ := acl.Scope(name)
		projection[name] = root.Path
	}
	raw, err := json.Marshal(projection)
	return sha256.Sum256(raw), err
}

func (a *App) mcpRunMutation(ctx context.Context, g mcpGrant, tool mcpTool, args map[string]any) (map[string]any, error) {
	id, _ := args["request_id"].(string)
	if canonical, err := jobs.CanonicalID(id); err != nil || canonical != id {
		return nil, mcpErr("INVALID_ARGUMENT", "request_id must be a canonical UUID")
	}
	payload, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	// Key the digest as arguments can include file contents or a share password.
	mac := hmac.New(sha256.New, a.key)
	mac.Write([]byte("finder-mcp/request-digest/"))
	mac.Write(payload)
	ref := mcpRequestRecord{owner: g.Actor.UserID, grantID: g.ID, id: id, tool: tool.Name}
	copy(ref.hash[:], mac.Sum(nil))
	delegated := mcpDelegatedRequest(tool.Name)
	g, first, completed, encrypted, err := a.mcpReserveRequest(ctx, ref, tool, args)
	if err != nil {
		return nil, err
	}
	if !first && !delegated {
		if tool.Reauthorize == nil {
			return nil, mcpErr("UNAVAILABLE", "Finder cannot reauthorize this request")
		}
		if err := tool.Reauthorize(ctx, g, args); err != nil {
			return nil, err
		}
		if len(encrypted) == 0 {
			return nil, mcpErr("CONFLICT", "Finder is still processing this request or its outcome is uncertain")
		}
		return a.mcpOpenRequestResult(ref.owner, ref.grantID, ref.id, ref.tool, ref.hash[:], encrypted)
	}
	if delegated && completed && tool.Name != "set_access_rule" {
		// A previously accepted operation may no longer have a retained job.
		// Its old UUID must not submit a different job after receipt cleanup.
		var exists bool
		err := a.db.Reader.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM finder_mcp_job_requests WHERE owner_id=? AND grant_id=? AND request_id=?)`,
			ref.owner, ref.grantID, ref.id).Scan(&exists)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, mcpErr("NOT_FOUND", "Finder job receipt is unavailable")
		}
	}
	// A delegated handler owns an atomic, idempotent transaction. Reentering it
	// recovers a result after interruption and performs its current job/ACL checks.
	body, err := tool.Run(ctx, g, args)
	if err != nil {
		if first {
			a.mcpAuditRequest(ref, "", mcpRequestOutcome(err))
		}
		return nil, err
	}
	if len(encrypted) != 0 {
		// The delegated handler has just rechecked the atomic receipt and
		// its operation-specific permissions. Return the accepted response.
		return a.mcpOpenRequestResult(ref.owner, ref.grantID, ref.id, ref.tool, ref.hash[:], encrypted)
	}
	encrypted, err = a.mcpSealRequestResult(ref.owner, ref.grantID, ref.id, ref.tool, ref.hash[:], body)
	if err != nil {
		return nil, err
	}
	durable, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := a.mcpCompleteRequest(durable, ref, encrypted, body); err != nil {
		return nil, err
	}
	return body, nil
}

func (a *App) mcpReserveRequest(ctx context.Context, ref mcpRequestRecord, tool mcpTool, args map[string]any) (mcpGrant, bool, bool, []byte, error) {
	var current mcpGrant
	var first bool
	var completed sql.NullInt64
	var result []byte
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		var err error
		current, err = a.mcpCurrentTx(ctx, tx, ref.grantID)
		if err != nil {
			return err
		}
		if allowed, _ := mcpAllowedScopes(current.Scopes, mcpToolRequirements(tool, args)); !allowed || current.Actor.UserID != ref.owner {
			return errForbidden
		}
		var legacy bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
SELECT 1 FROM finder_mcp_legacy_requests WHERE owner=? AND request_id=?)`, ref.owner, ref.id).Scan(&legacy); err != nil {
			return err
		}
		if legacy {
			return mcpErr("CONFLICT", "The request was reserved before the Finder upgrade")
		}
		// The writer transaction prevents changes to the committed ACL snapshot
		// until this request has been bound to its projected source roots.
		ref.projection, err = a.mcpRequestProjection(ctx, current, args)
		if err != nil {
			return err
		}
		var storedTool string
		var storedHash, projection []byte
		err = tx.QueryRowContext(ctx, `SELECT tool,digest,projection,completed_at,result
			FROM finder_mcp_requests WHERE owner=? AND grant_id=? AND request_id=?`, ref.owner, ref.grantID, ref.id).
			Scan(&storedTool, &storedHash, &projection, &completed, &result)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `INSERT INTO finder_mcp_requests
				(owner,grant_id,request_id,tool,digest,projection,created_at) VALUES(?,?,?,?,?,?,?)`,
				ref.owner, ref.grantID, ref.id, ref.tool, ref.hash[:], ref.projection[:], a.clock().Unix())
			first = err == nil
			return err
		case err != nil:
			return err
		case storedTool != ref.tool || !hmac.Equal(storedHash, ref.hash[:]):
			return mcpErr("CONFLICT", "request_id is already bound to different arguments")
		case !bytes.Equal(projection, ref.projection[:]):
			return mcpErr("FORBIDDEN", "The Finder source scope for this request has changed")
		default:
			return nil
		}
	})
	return current, first, completed.Valid, result, err
}

func (a *App) mcpCompleteRequest(ctx context.Context, ref mcpRequestRecord, encrypted []byte, result map[string]any) error {
	return store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		now := a.clock().Unix()
		updated, err := tx.ExecContext(ctx, `UPDATE finder_mcp_requests SET completed_at=?,result=?
			WHERE owner=? AND grant_id=? AND request_id=? AND completed_at IS NULL`,
			now, encrypted, ref.owner, ref.grantID, ref.id)
		if err != nil {
			return err
		}
		changed, err := updated.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		job, _ := result["job_id"].(string)
		return mcpInsertAudit(ctx, tx, ref, job, now, "complete")
	})
}

func mcpRequestOutcome(err error) string {
	code, _ := mcpErrorDetails(err)
	switch code {
	case "INVALID_ARGUMENT", "NOT_FOUND", "CONFLICT", "UNSUPPORTED", "FORBIDDEN", "UNAUTHORIZED",
		"BUSY", "UNAVAILABLE", "INTERNAL":
		return code
	default:
		return "ERROR"
	}
}

func (a *App) mcpAuditRequest(ref mcpRequestRecord, job, outcome string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := mcpInsertAudit(ctx, a.db.Writer, ref, job, a.clock().Unix(), outcome); err != nil {
		a.log.Print("unable to record MCP request audit")
	}
}

type mcpAuditWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func mcpInsertAudit(ctx context.Context, writer mcpAuditWriter, ref mcpRequestRecord, job string, at int64, outcome string) error {
	_, err := writer.ExecContext(ctx, `INSERT INTO finder_mcp_audit
		(owner,grant_id,request_id,tool,job_id,created_at,outcome) VALUES (?,?,?,?,NULLIF(?,''),?,?)`,
		ref.owner, ref.grantID, ref.id, ref.tool, job, at, outcome)
	return err
}

func (a *App) mcpRequestAEAD() (cipher.AEAD, error) {
	mac := hmac.New(sha256.New, a.key)
	mac.Write([]byte("finder-mcp/request-result"))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func mcpRequestAAD(owner, grantID, id, tool string, digest []byte) []byte {
	return []byte(strings.Join([]string{owner, id, tool, grantID, hex.EncodeToString(digest)}, "/"))
}

func (a *App) mcpSealRequestResult(owner, grantID, id, tool string, digest []byte, body map[string]any) ([]byte, error) {
	plain, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	aead, err := a.mcpRequestAEAD()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	return aead.Seal(nonce, nonce, plain, mcpRequestAAD(owner, grantID, id, tool, digest)), nil
}

func (a *App) mcpOpenRequestResult(owner, grantID, id, tool string, digest, sealed []byte) (map[string]any, error) {
	aead, err := a.mcpRequestAEAD()
	if err != nil {
		return nil, err
	}
	size := aead.NonceSize()
	if len(sealed) < size+aead.Overhead() {
		return nil, errors.New("invalid MCP receipt")
	}
	plain, err := aead.Open(nil, sealed[:size], sealed[size:], mcpRequestAAD(owner, grantID, id, tool, digest))
	if err != nil {
		return nil, err
	}
	out := make(map[string]any)
	if err := mcpDecode(bytes.NewReader(plain), &out); err != nil {
		return nil, err
	}
	return out, nil
}
