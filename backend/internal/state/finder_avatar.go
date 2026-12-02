package state

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
)

func FinderAvatar(ctx context.Context, owner uint64) ([]byte, error) {
	var png []byte
	err := sqlDb.DB().QueryRowContext(ctx, "SELECT png FROM finder_avatars WHERE user_id=?", strconv.FormatUint(owner, 10)).Scan(&png)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return png, err
}

func SetFinderAvatar(ctx context.Context, owner uint64, png []byte) error {
	id := strconv.FormatUint(owner, 10)
	if png == nil {
		_, err := sqlDb.DB().ExecContext(ctx, "DELETE FROM finder_avatars WHERE user_id=?", id)
		return err
	}
	_, err := sqlDb.DB().ExecContext(ctx, `INSERT INTO finder_avatars(user_id,png) VALUES(?,?)
		ON CONFLICT(user_id) DO UPDATE SET png=excluded.png`, id, png)
	return err
}
