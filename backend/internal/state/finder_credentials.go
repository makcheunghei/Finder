package state

import (
	"database/sql"
	"strconv"
)

// Finder credentials are independent of profile settings and legacy passkey MFA.
// A scope is either "native" or a WebAuthn relying party.
func FinderCredentials(owner uint64, scope string) (map[string][]byte, error) {
	rows, err := sqlDb.DB().Query("SELECT credential_id, record FROM finder_credentials WHERE user_id=? AND scope=?", strconv.FormatUint(owner, 10), scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string][]byte{}
	for rows.Next() {
		var id string
		var record []byte
		if err := rows.Scan(&id, &record); err != nil {
			return nil, err
		}
		result[id] = record
	}
	return result, rows.Err()
}

func AddFinderCredential(owner uint64, scope, id string, record []byte) error {
	_, err := sqlDb.DB().Exec("INSERT INTO finder_credentials(user_id,scope,credential_id,record) VALUES(?,?,?,?)", strconv.FormatUint(owner, 10), scope, id, record)
	return err
}

// Compare the exact record validated by the assertion. A revoked or concurrently
// advanced credential must never be reinserted or have its counter rolled back.
func AdvanceFinderCredential(owner uint64, scope, id string, prior, record []byte) error {
	res, err := sqlDb.DB().Exec("UPDATE finder_credentials SET record=? WHERE user_id=? AND scope=? AND credential_id=? AND record=?", record, strconv.FormatUint(owner, 10), scope, id, prior)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return sql.ErrNoRows
	}
	return nil
}
func RemoveFinderCredential(owner uint64, scope, id string) error {
	_, err := sqlDb.DB().Exec("DELETE FROM finder_credentials WHERE user_id=? AND scope=? AND credential_id=?", strconv.FormatUint(owner, 10), scope, id)
	return err
}
