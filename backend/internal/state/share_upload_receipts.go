package state

import (
	"database/sql"
	"errors"
	"sync"
	"time"
)

type ShareUploadReceipt struct {
	Target         string
	Version        string
	Offset, Total  int64
	FinalChunkHash []byte
}

const shareUploadReceiptTTL = 24 * time.Hour

var shareUploadReceiptSchema struct {
	sync.Mutex
	db *sql.DB
}

// Each open Finder database gets its own receipt table, including existing
// installations that have not yet processed an upload receipt.
func ensureShareUploadReceiptTable(db *sql.DB) error {
	shareUploadReceiptSchema.Lock()
	defer shareUploadReceiptSchema.Unlock()
	if shareUploadReceiptSchema.db == db {
		return nil
	}
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS finder_share_upload_receipts (
		id TEXT PRIMARY KEY, target TEXT NOT NULL, version TEXT NOT NULL,
		chunk_offset INTEGER NOT NULL, total_size INTEGER NOT NULL,
		chunk_hash BLOB NOT NULL, expires INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_finder_share_upload_receipts_expires
		ON finder_share_upload_receipts(expires);`)
	if err == nil {
		shareUploadReceiptSchema.db = db
	}
	return err
}

func GetShareUploadReceipt(id string) (ShareUploadReceipt, bool, error) {
	sharesMux.RLock()
	defer sharesMux.RUnlock()
	var receipt ShareUploadReceipt
	if sqlDb == nil {
		return receipt, false, ErrShareUnavailable
	}
	db := sqlDb.DB()
	if err := ensureShareUploadReceiptTable(db); err != nil {
		return receipt, false, err
	}
	err := db.QueryRow(`SELECT target, version, chunk_offset, total_size, chunk_hash
		FROM finder_share_upload_receipts WHERE id = ? AND expires > ?`, id, time.Now().Unix()).
		Scan(&receipt.Target, &receipt.Version, &receipt.Offset, &receipt.Total, &receipt.FinalChunkHash)
	if errors.Is(err, sql.ErrNoRows) {
		return receipt, false, nil
	}
	return receipt, err == nil, err
}

func SaveShareUploadReceipt(id string, receipt ShareUploadReceipt) error {
	sharesMux.RLock()
	defer sharesMux.RUnlock()
	if sqlDb == nil {
		return ErrShareUnavailable
	}
	db := sqlDb.DB()
	if err := ensureShareUploadReceiptTable(db); err != nil {
		return err
	}
	now := time.Now()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("DELETE FROM finder_share_upload_receipts WHERE expires <= ?", now.Unix()); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO finder_share_upload_receipts
		(id, target, version, chunk_offset, total_size, chunk_hash, expires)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, receipt.Target, receipt.Version, receipt.Offset, receipt.Total, receipt.FinalChunkHash,
		now.Add(shareUploadReceiptTTL).Unix()); err != nil {
		return err
	}
	return tx.Commit()
}
