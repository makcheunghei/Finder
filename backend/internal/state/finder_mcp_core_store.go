package state

import (
	"context"
	"errors"
	"strconv"
)

type FinderMCPRequest struct {
	Owner                            uint64
	ID, Tool, Binding, Digest, JobID string
	Result                           []byte
	Updated                          int64
}

type FinderMCPAuditEvent struct {
	Owner                                               uint64
	ClientID, Tool, RequestID, JobID, Outcome, SourceIP string
	At                                                  int64
}

// InitFinderMCPStore is called only when the MCP endpoint is enabled.
func InitFinderMCPStore(ctx context.Context) error {
	if sqlDb == nil {
		return errors.New("Finder state unavailable")
	}
	_, err := sqlDb.DB().ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS finder_mcp_requests (
	owner TEXT NOT NULL, request_id TEXT NOT NULL, tool TEXT NOT NULL,
	binding TEXT NOT NULL, digest TEXT NOT NULL, result BLOB,
	job_id TEXT NOT NULL DEFAULT '', updated INTEGER NOT NULL,
	PRIMARY KEY (owner, request_id)
);
CREATE TABLE IF NOT EXISTS finder_mcp_audit (
	id INTEGER PRIMARY KEY, owner TEXT NOT NULL, client_id TEXT NOT NULL, tool TEXT NOT NULL,
	request_id TEXT NOT NULL, job_id TEXT NOT NULL, outcome TEXT NOT NULL, source_ip TEXT NOT NULL, at INTEGER NOT NULL
);`)
	return err
}

func FinderMCPPreviousRequest(ctx context.Context, owner uint64, id string) (FinderMCPRequest, error) {
	record := FinderMCPRequest{Owner: owner, ID: id}
	err := sqlDb.DB().QueryRowContext(ctx, `SELECT tool, binding, digest, result, job_id, updated
		FROM finder_mcp_requests WHERE owner=? AND request_id=?`, strconv.FormatUint(owner, 10), id).
		Scan(&record.Tool, &record.Binding, &record.Digest, &record.Result, &record.JobID, &record.Updated)
	return record, err
}

// ReserveFinderMCPRequest claims the account/UUID before any side effect and
// atomically records the start of the attempt.
func ReserveFinderMCPRequest(ctx context.Context, record FinderMCPRequest, event FinderMCPAuditEvent) (bool, error) {
	tx, err := sqlDb.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO finder_mcp_requests
		(owner, request_id, tool, binding, digest, updated) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (owner, request_id) DO NOTHING`,
		strconv.FormatUint(record.Owner, 10), record.ID, record.Tool, record.Binding, record.Digest, record.Updated)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return false, err
	}
	_, err = tx.ExecContext(ctx, mcpAuditInsert, strconv.FormatUint(event.Owner, 10), event.ClientID, event.Tool, event.RequestID,
		event.JobID, event.Outcome, event.SourceIP, event.At)
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// FinishFinderMCPRequest commits the encrypted recovery result with its audit
// event. A crash before this commit leaves the reservation in place.
func FinishFinderMCPRequest(ctx context.Context, record FinderMCPRequest, event FinderMCPAuditEvent) error {
	tx, err := sqlDb.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE finder_mcp_requests SET result=?, job_id=?, updated=?
		WHERE owner=? AND request_id=? AND result IS NULL`,
		record.Result, record.JobID, record.Updated, strconv.FormatUint(record.Owner, 10), record.ID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("Finder MCP reservation missing")
	}
	_, err = tx.ExecContext(ctx, mcpAuditInsert, strconv.FormatUint(event.Owner, 10), event.ClientID, event.Tool, event.RequestID,
		event.JobID, event.Outcome, event.SourceIP, event.At)
	if err != nil {
		return err
	}
	return tx.Commit()
}

const mcpAuditInsert = `INSERT INTO finder_mcp_audit (owner, client_id, tool, request_id, job_id, outcome, source_ip, at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?)`

func RecordFinderMCPAudit(ctx context.Context, event FinderMCPAuditEvent) error {
	_, err := sqlDb.DB().ExecContext(ctx, mcpAuditInsert, strconv.FormatUint(event.Owner, 10), event.ClientID, event.Tool, event.RequestID,
		event.JobID, event.Outcome, event.SourceIP, event.At)
	return err
}
