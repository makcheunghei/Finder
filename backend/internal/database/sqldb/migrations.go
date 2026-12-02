// Modified by Web Finder contributors in 2026 from FileBrowser Quantum v2.1.0-stable.

package sqldb

import (
	"database/sql"
	"fmt"
)

// currentSchemaVersion is the SQLite schema marker for this codebase.
const currentSchemaVersion = 4

// Schema creates all tables for the SQLite database
func createSchema(db *sql.DB) error {
	schema := `
	-- Schema version tracking
	CREATE TABLE IF NOT EXISTS schema_version (
		version INTEGER PRIMARY KEY,
		updated_at INTEGER NOT NULL
	);

	-- Users: user_id is the primary key (stable identity); username is unique (one active login per name)
	CREATE TABLE IF NOT EXISTS users (
		user_id TEXT PRIMARY KEY NOT NULL,
		username TEXT NOT NULL UNIQUE,
		perm_api INTEGER NOT NULL DEFAULT 0,
		perm_admin INTEGER NOT NULL DEFAULT 0,
		perm_realtime INTEGER NOT NULL DEFAULT 0,
		user_data TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_users_admin ON users(perm_admin);
	CREATE INDEX IF NOT EXISTS idx_users_api ON users(perm_api);

	CREATE TABLE IF NOT EXISTS finder_avatars (
		user_id TEXT PRIMARY KEY NOT NULL REFERENCES users(user_id) ON DELETE CASCADE,
		png BLOB NOT NULL
	);

	CREATE TABLE IF NOT EXISTS finder_credentials (
		user_id TEXT NOT NULL REFERENCES users(user_id) ON DELETE CASCADE,
		scope TEXT NOT NULL, credential_id TEXT NOT NULL, record BLOB NOT NULL,
		PRIMARY KEY(scope, credential_id)
	);
	CREATE INDEX IF NOT EXISTS idx_finder_credentials_user ON finder_credentials(user_id, scope);

	-- Shares (owner is user_id)
	CREATE TABLE IF NOT EXISTS shares (
		hash TEXT PRIMARY KEY,
		user_id TEXT NOT NULL,
		source TEXT NOT NULL,
		path TEXT NOT NULL,
		expire INTEGER NOT NULL DEFAULT 0,
		downloads INTEGER NOT NULL DEFAULT 0,
		password_hash TEXT,
		user_downloads TEXT,
		share_settings TEXT NOT NULL,
		version INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_shares_user_id ON shares(user_id);
	CREATE INDEX IF NOT EXISTS idx_shares_source ON shares(source);
	CREATE INDEX IF NOT EXISTS idx_shares_path ON shares(path);
	CREATE INDEX IF NOT EXISTS idx_shares_expire ON shares(expire);
	CREATE INDEX IF NOT EXISTS idx_shares_source_path ON shares(source, path);

	CREATE TABLE IF NOT EXISTS finder_trash (
		id TEXT PRIMARY KEY, owner TEXT NOT NULL, source TEXT NOT NULL, source_root TEXT NOT NULL,
		scope TEXT NOT NULL, path TEXT NOT NULL, original TEXT NOT NULL, vault TEXT NOT NULL,
		device TEXT NOT NULL, inode TEXT NOT NULL, size INTEGER NOT NULL, is_dir INTEGER NOT NULL,
		deleted_at TEXT NOT NULL, state TEXT NOT NULL, restore_path TEXT NOT NULL DEFAULT '',
		restore_real TEXT NOT NULL DEFAULT '', adjustments TEXT NOT NULL DEFAULT '{}'
	);
	CREATE INDEX IF NOT EXISTS finder_trash_owner ON finder_trash(owner, state, id);
	CREATE TABLE IF NOT EXISTS finder_retention (
		source TEXT NOT NULL, source_root TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 0,
		days INTEGER NOT NULL CHECK(days BETWEEN 1 AND 3650), PRIMARY KEY(source,source_root)
	);
	CREATE INDEX IF NOT EXISTS finder_trash_retention ON finder_trash(source,source_root,id,deleted_at) WHERE state='trashed';
	CREATE INDEX IF NOT EXISTS finder_trash_purging ON finder_trash(source,source_root,id) WHERE state='purging';
	CREATE TABLE IF NOT EXISTS finder_requests (
		owner TEXT NOT NULL, id TEXT NOT NULL, fingerprint TEXT NOT NULL,
		response BLOB, status INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(owner, id)
	);
	CREATE TABLE IF NOT EXISTS finder_disabled_shares (hash TEXT PRIMARY KEY);
	CREATE TRIGGER IF NOT EXISTS finder_revoke_deleted_owner_shares AFTER DELETE ON users BEGIN
		INSERT OR IGNORE INTO finder_disabled_shares(hash) SELECT hash FROM shares WHERE user_id=OLD.user_id;
	END;
	CREATE TABLE IF NOT EXISTS finder_copies (
		id TEXT PRIMARY KEY, owner TEXT NOT NULL, spec TEXT NOT NULL, state TEXT NOT NULL,
		total INTEGER NOT NULL DEFAULT 0, copied INTEGER NOT NULL DEFAULT 0, completed INTEGER NOT NULL DEFAULT 0,
		known INTEGER NOT NULL DEFAULT 0, current TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '',
		restart INTEGER NOT NULL DEFAULT 0, rate REAL NOT NULL DEFAULT 0, hidden INTEGER NOT NULL DEFAULT 0,
		created INTEGER NOT NULL, updated INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS finder_copies_owner ON finder_copies(owner,hidden,created);
	CREATE TABLE IF NOT EXISTS finder_copy_parts (
		job TEXT NOT NULL, ordinal INTEGER NOT NULL, fingerprint TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT 0, publish_id TEXT NOT NULL DEFAULT '', finished INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(job, ordinal)
	);
	CREATE TABLE IF NOT EXISTS finder_job_dependencies(job TEXT PRIMARY KEY,parent TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS finder_job_parent ON finder_job_dependencies(parent);
 CREATE TABLE IF NOT EXISTS finder_transfer_parts (
 job TEXT NOT NULL, ordinal INTEGER NOT NULL, parent INTEGER NOT NULL DEFAULT -1,
 source_guard TEXT NOT NULL DEFAULT '', source_dir TEXT NOT NULL DEFAULT '', target_dir TEXT NOT NULL DEFAULT '',
 destination TEXT NOT NULL DEFAULT '', outcome TEXT NOT NULL DEFAULT '', PRIMARY KEY(job,ordinal));
 CREATE TABLE IF NOT EXISTS finder_transfer_conflicts (
 job TEXT PRIMARY KEY, ordinal INTEGER NOT NULL, token TEXT NOT NULL, binding TEXT NOT NULL, family TEXT NOT NULL,
 detail TEXT NOT NULL, choice TEXT NOT NULL DEFAULT '');
 CREATE TABLE IF NOT EXISTS finder_transfer_rules (job TEXT NOT NULL,family TEXT NOT NULL,choice TEXT NOT NULL,PRIMARY KEY(job,family));
 CREATE TABLE IF NOT EXISTS finder_copy_intents(job TEXT PRIMARY KEY,input TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS finder_commands (
		job TEXT PRIMARY KEY, kind TEXT NOT NULL, request_hash TEXT NOT NULL,
		code INTEGER NOT NULL DEFAULT 0, ordinal INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS finder_command_parts (
		job TEXT NOT NULL, ordinal INTEGER NOT NULL, guard TEXT NOT NULL DEFAULT '', trash_id TEXT NOT NULL DEFAULT '',
		destination TEXT NOT NULL DEFAULT '', ready INTEGER NOT NULL DEFAULT 0, received INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(job,ordinal)
	);
	CREATE INDEX IF NOT EXISTS finder_command_trash ON finder_command_parts(trash_id);
	CREATE TABLE IF NOT EXISTS finder_library (
		owner TEXT NOT NULL, source TEXT NOT NULL, path TEXT NOT NULL,
		device TEXT NOT NULL, inode TEXT NOT NULL, favorite INTEGER NOT NULL DEFAULT 0,
		tags TEXT NOT NULL DEFAULT '[]', opened INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(owner,source,path)
	);
	-- Access rules table
	CREATE TABLE IF NOT EXISTS access_rules (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		source TEXT NOT NULL,
		path TEXT NOT NULL,
		rule_data TEXT NOT NULL,
		UNIQUE(source, path)
	);
	CREATE INDEX IF NOT EXISTS idx_access_rules_source ON access_rules(source);
	CREATE INDEX IF NOT EXISTS idx_access_rules_path ON access_rules(path);
	CREATE INDEX IF NOT EXISTS idx_access_rules_source_path ON access_rules(source, path);

	-- Groups table
	CREATE TABLE IF NOT EXISTS groups (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT UNIQUE NOT NULL,
		members TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_groups_name ON groups(name);

	-- Revoked tokens table
	CREATE TABLE IF NOT EXISTS revoked_tokens (
		token_hash TEXT PRIMARY KEY,
		revoked_at INTEGER NOT NULL
	);

	-- Hashed tokens (minimal JWT → owner user_id)
	CREATE TABLE IF NOT EXISTS hashed_tokens (
		token_hash TEXT PRIMARY KEY,
		user_id TEXT NOT NULL,
		is_session INTEGER NOT NULL DEFAULT 0,
		expires_at INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_hashed_tokens_user_id ON hashed_tokens(user_id);

	-- Index info table
	CREATE TABLE IF NOT EXISTS index_info (
		path TEXT PRIMARY KEY,
		source TEXT NOT NULL,
		complexity INTEGER NOT NULL DEFAULT 0,
		num_dirs INTEGER NOT NULL DEFAULT 0,
		num_files INTEGER NOT NULL DEFAULT 0,
		scanners TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_index_info_source ON index_info(source);

	-- Auth methods table
	CREATE TABLE IF NOT EXISTS auth_methods (
		type TEXT PRIMARY KEY,
		config TEXT NOT NULL
	);

	-- Settings table
	CREATE TABLE IF NOT EXISTS settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);

	-- Activity audit log (append-only; purged by retention policy)
	CREATE TABLE IF NOT EXISTS activity_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		created_at INTEGER NOT NULL,
		user_id TEXT NOT NULL,
		event_type TEXT NOT NULL,
		source TEXT,
		path TEXT,
		target_path TEXT,
		ip_address TEXT,
		status INTEGER NOT NULL,
		success INTEGER NOT NULL DEFAULT 1,
		details TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_activity_created_at ON activity_log(created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_activity_user_created ON activity_log(user_id, created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_activity_event_created ON activity_log(event_type, created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_activity_user_event_created ON activity_log(user_id, event_type, created_at DESC);

	-- Folder quotas (path-bound caps; meter: index_size | accounted)
	CREATE TABLE IF NOT EXISTS quotas (
		id TEXT PRIMARY KEY NOT NULL,
		source TEXT NOT NULL,
		path TEXT NOT NULL,
		user_id TEXT,
		limit_bytes INTEGER NOT NULL DEFAULT 0,
		meter TEXT NOT NULL DEFAULT 'index_size',
		created_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_quotas_source ON quotas(source);
	CREATE INDEX IF NOT EXISTS idx_quotas_source_path ON quotas(source, path);

	-- Accounted usage counters (scope, share, optional folder accounted in future)
	CREATE TABLE IF NOT EXISTS quota_counters (
		quota_id TEXT PRIMARY KEY NOT NULL,
		used_bytes INTEGER NOT NULL DEFAULT 0,
		reserved_bytes INTEGER NOT NULL DEFAULT 0,
		version INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL
	);
	`

	_, err := db.Exec(schema)
	if err != nil {
		return fmt.Errorf("failed to create schema: %w", err)
	}

	return nil
}

// initializeSchemaVersion sets the initial schema version
func initializeSchemaVersion(db *sql.DB) error {
	var count int
	err := db.QueryRow("SELECT COUNT(*) FROM schema_version").Scan(&count)
	if err != nil {
		return fmt.Errorf("failed to check schema version: %w", err)
	}

	if count == 0 {
		_, err = db.Exec("INSERT INTO schema_version (version, updated_at) VALUES (?, ?)",
			currentSchemaVersion, currentTimestamp())
		if err != nil {
			return fmt.Errorf("failed to initialize schema version: %w", err)
		}
	}

	return nil
}

// getSchemaVersion returns the current schema version from the database
func getSchemaVersion(db *sql.DB) (int, error) {
	var version int
	err := db.QueryRow("SELECT version FROM schema_version ORDER BY version DESC LIMIT 1").Scan(&version)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("failed to get schema version: %w", err)
	}
	return version, nil
}

func runMigrations(db *sql.DB, fromVersion int) error {
	if fromVersion > currentSchemaVersion {
		_, err := db.Exec("UPDATE schema_version SET version = ?, updated_at = ?",
			currentSchemaVersion, currentTimestamp())
		if err != nil {
			return fmt.Errorf("failed to normalize schema version: %w", err)
		}
		return nil
	}
	if fromVersion >= currentSchemaVersion {
		return nil
	}

	for v := fromVersion + 1; v <= currentSchemaVersion; v++ {
		switch v {
		case 1:
			// Canonical schema is createSchema + Bolt import; no step migrations.
		case 2:
			if err := migrateV2(db); err != nil {
				return err
			}
			if err := normalizeLegacyShareTokens(db); err != nil {
				return err
			}
		case 3:
			if err := addHashedTokenSessionColumn(db); err != nil {
				return err
			}
		case 4:
			if err := addHashedTokenExpiryColumn(db); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown schema version: %d", v)
		}
	}

	_, err := db.Exec("UPDATE schema_version SET version = ?, updated_at = ?",
		currentSchemaVersion, currentTimestamp())
	if err != nil {
		return fmt.Errorf("failed to update schema version: %w", err)
	}

	return nil
}

func migrateV2(db *sql.DB) error {
	schema := `
	CREATE TABLE IF NOT EXISTS quotas (
		id TEXT PRIMARY KEY NOT NULL,
		source TEXT NOT NULL,
		path TEXT NOT NULL,
		user_id TEXT,
		limit_bytes INTEGER NOT NULL DEFAULT 0,
		meter TEXT NOT NULL DEFAULT 'index_size',
		created_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_quotas_source ON quotas(source);
	CREATE INDEX IF NOT EXISTS idx_quotas_source_path ON quotas(source, path);

	CREATE TABLE IF NOT EXISTS quota_counters (
		quota_id TEXT PRIMARY KEY NOT NULL,
		used_bytes INTEGER NOT NULL DEFAULT 0,
		reserved_bytes INTEGER NOT NULL DEFAULT 0,
		version INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL
	);
	`
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("migrate v2: %w", err)
	}
	return migrateV2AddMeterColumn(db)
}

func migrateV2AddMeterColumn(db *sql.DB) error {
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('quotas') WHERE name = 'meter'`).Scan(&count); err != nil {
		return fmt.Errorf("migrate v2 meter column check: %w", err)
	}
	if count > 0 {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE quotas ADD COLUMN meter TEXT NOT NULL DEFAULT 'index_size'`); err != nil {
		return fmt.Errorf("migrate v2 add meter column: %w", err)
	}
	return nil
}

// addHashedTokenSessionColumn adds the is_session flag to pre-existing
// hashed_tokens tables. Existing rows are treated as non-session (API) tokens.
func addHashedTokenSessionColumn(db *sql.DB) error {
	hasColumn, err := tableHasColumn(db, "hashed_tokens", "is_session")
	if err != nil {
		return err
	}
	if hasColumn {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE hashed_tokens ADD COLUMN is_session INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("failed to add hashed_tokens.is_session: %w", err)
	}
	return nil
}

// addHashedTokenExpiryColumn adds the expires_at timestamp to pre-existing
// hashed_tokens tables. Existing rows get 0 (unknown expiry) and are left
// untouched; expiry is recorded for newly registered tokens.
func addHashedTokenExpiryColumn(db *sql.DB) error {
	hasColumn, err := tableHasColumn(db, "hashed_tokens", "expires_at")
	if err != nil {
		return err
	}
	if hasColumn {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE hashed_tokens ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("failed to add hashed_tokens.expires_at: %w", err)
	}
	return nil
}

// tableHasColumn reports whether table/column exists in the current schema.
func tableHasColumn(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, fmt.Errorf("failed to inspect table %s: %w", table, err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid       int
			name      string
			ctype     string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dfltValue, &pk); err != nil {
			return false, fmt.Errorf("failed to scan table_info(%s): %w", table, err)
		}
		if name == column {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("error iterating table_info(%s): %w", table, err)
	}
	return false, nil
}
