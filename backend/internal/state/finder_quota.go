package state

import (
	"encoding/json"
	"errors"
	"path"
	"strings"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/quota"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/logger"
)

var ErrFinderQuota = errors.New("還原目的地的配額不足")

// The recorded directory totals keep folder quotas correct even if a parent was
// trashed and its entry is no longer visible to the active filesystem index.
type finderAdjustments struct {
	DeleteAdjustments
	Subtrees      map[string]int64 `json:",omitempty"`
	RestoreDeltas map[string]int64 `json:",omitempty"`
}

func finderRetainedUsage(source, folder string) int64 {
	if sqlDb == nil {
		return 0
	}
	var used int64
	err := sqlDb.DB().QueryRow(`SELECT COALESCE(SUM(
	CASE WHEN ?='/' OR rtrim(scope,'/') || path = ?
	     OR substr(rtrim(scope,'/') || path,1,length(?)+1) = ? || '/'
	     THEN size ELSE COALESCE(
	      (SELECT value FROM json_each(adjustments, '$.Subtrees') WHERE key=?),0) END
	),0) FROM finder_trash WHERE source=? AND state IN ('trashed','restoring','purging')`,
		folder, folder, folder, folder, folder, source).Scan(&used)
	if err != nil {
		logger.Errorf("cannot measure retained Finder quota: %v", err)
		// Do not offer apparently free space if the retained-byte ledger is unavailable.
		return 1 << 60
	}
	return used
}

func prepareFinderRestore(user *users.User, t FinderTrashItem, dest finderEntry) (string, error) {
	var record finderAdjustments
	if err := json.Unmarshal([]byte(t.Adjustments), &record); err != nil {
		return "", err
	}
	from := path.Clean(utils.JoinScopedIndexPath(t.Scope, t.Path))
	to := path.Clean(dest.indexPath)
	record.RestoreDeltas = make(map[string]int64)
	var checks []QuotaReserveCheck
	for _, folder := range ListFolderQuotasForSource(t.Root) {
		if folder.LimitBytes <= 0 || (folder.UserID != 0 && folder.UserID != user.ID) {
			continue
		}
		folderPath := normalizeQuotaPath(folder.Path)
		coveredBytes := func(location string) int64 {
			if indexPathCovers(folderPath, location) {
				return t.Size
			}
			if t.IsDir && indexPathCovers(location, folderPath) {
				rel := strings.TrimPrefix(folderPath, location+"/")
				return record.Subtrees[path.Join(from, rel)]
			}
			return 0
		}
		delta := coveredBytes(to) - coveredBytes(from)
		if delta == 0 {
			continue
		}
		snapshot := FolderQuotaSnapshot(folder, t.Source)
		if delta > 0 {
			checks = append(checks, QuotaReserveCheck{QuotaID: folder.ID, Kind: "folder", Meter: snapshot.EffectiveMeter,
				LimitBytes: folder.LimitBytes, UsedBytes: snapshot.UsedBytes, DeltaBytes: delta})
		}
		if snapshot.EffectiveMeter == quota.MeterAccounted {
			record.RestoreDeltas[folder.ID] = delta
		}
	}
	data, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	if err = ReserveQuota(t.ID, checks); err != nil {
		return "", errors.Join(ErrFinderQuota, err)
	}
	return string(data), nil
}
