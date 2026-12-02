package state

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/fileutils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
)

var inputLocks [64]sync.Mutex

func inputLock(id string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return &inputLocks[h.Sum32()%uint32(len(inputLocks))]
}

type JobInput struct {
	Ordinal int      `json:"ordinal"`
	Name    string   `json:"name"`
	Size    int64    `json:"size"`
	Offset  int64    `json:"offset"`
	Ready   bool     `json:"ready"`
	Chunks  []string `json:"chunks,omitempty"`
}

func JobInputManifest(u *users.User, id string, verify bool) ([]JobInput, error) {
	j, e := getCopy(u.ID, id)
	if e != nil {
		return nil, e
	}
	if j.Kind != "upload" {
		return nil, ErrFinderPath
	}
	lock := inputLock(id)
	lock.Lock()
	defer lock.Unlock()
	result := []JobInput{}
	for i, t := range j.targets {
		if t.Directory {
			continue
		}
		var ready bool
		if e = sqlDb.DB().QueryRow("SELECT ready FROM finder_command_parts WHERE job=? AND ordinal=?", id, i).Scan(&ready); e != nil {
			return nil, e
		}
		off := t.Size
		if !ready {
			dir, e := partDir(t, id, i)
			if e != nil {
				return nil, e
			}
			stat, e := os.Lstat(filepath.Join(dir, "item"))
			if errors.Is(e, fs.ErrNotExist) {
				off = 0
			} else if e != nil {
				return nil, e
			} else {
				off = stat.Size()
			}
		}
		input := JobInput{Ordinal: i, Name: t.ToPath, Size: t.Size, Offset: off, Ready: ready}
		if verify && !ready && off > 0 {
			dir, e := partDir(t, id, i)
			if e != nil {
				return nil, e
			}
			f, e := os.Open(filepath.Join(dir, "item"))
			if e != nil {
				return nil, e
			}
			for pos := int64(0); pos < off; {
				n := min(int64(4<<20), off-pos)
				h := sha256.New()
				_, e = io.CopyN(h, f, n)
				if e != nil {
					f.Close()
					return nil, e
				}
				input.Chunks = append(input.Chunks, hex.EncodeToString(h.Sum(nil)))
				pos += n
			}
			f.Close()
		}
		result = append(result, input)
	}
	return result, nil
}

// One chunk is acknowledged only after sync. A lost reply is resolved by reading
// the server offset. This endpoint never accepts an arbitrary filesystem path.
func ReceiveJobInput(u *users.User, id string, i int, offset, length int64, body io.Reader) (receipt JobInput, resultErr error) {
	var zero JobInput
	lock := inputLock(id)
	lock.Lock()
	defer lock.Unlock()
	j, e := getCopy(u.ID, id)
	if e != nil {
		return zero, e
	}
	if j.Kind != "upload" || i < 0 || i >= len(j.targets) || length < 0 || length > 8<<20 || offset < 0 {
		return zero, ErrFinderPath
	}
	t := j.targets[i]
	if t.Directory || offset > t.Size || length > t.Size-offset {
		return zero, ErrFinderPath
	}
	if j.State != "waiting" {
		return zero, ErrCopyAction
	}
	defer func() {
		if resultErr == nil || errors.Is(resultErr, io.EOF) || errors.Is(resultErr, io.ErrUnexpectedEOF) || errors.Is(resultErr, context.Canceled) {
			return
		}
		code, note := jobError(resultErr)
		if code == 409 || code == 400 || errors.Is(resultErr, syscall.ECONNRESET) {
			return
		}
		tx, txErr := sqlDb.DB().Begin()
		if txErr != nil {
			return
		}
		defer rollbackFinderTx(tx)
		r, txErr := tx.Exec("UPDATE finder_copies SET state='failed',reason=?,current=?,updated=? WHERE id=? AND state='waiting'", note, filepath.Base(t.ToPath), time.Now().UnixMilli(), id)
		if txErr != nil {
			return
		}
		n, txErr := r.RowsAffected()
		if txErr != nil || n != 1 {
			return
		}
		if _, txErr = tx.Exec("UPDATE finder_commands SET code=?,ordinal=? WHERE job=?", code, i, id); txErr == nil {
			_ = tx.Commit()
		}
	}()
	if e = writeRights(u, t.ToSource, "create"); e != nil {
		return zero, e
	}
	to, e := jobEntry(u, t.ToSource, t.ToPath)
	if e != nil {
		return zero, e
	}
	checks := BuildCopyMoveReserveChecks(u, t.ToSource, to.idx.Path, "", to.indexPath, "copy", t.Size, 0, "", 0)
	if e = ReserveQuota(partSession(id, i), checks); e != nil {
		return zero, errors.Join(ErrFinderQuota, e)
	}
	dir, e := partDir(t, id, i)
	if e != nil {
		return zero, e
	}
	if e = ensureJobStage(dir); e != nil {
		return zero, e
	}
	f, e := os.OpenFile(filepath.Join(dir, "item"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, fileutils.EffectiveFilePerm())
	if e != nil {
		return zero, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return zero, e
	}
	if st.Size() != offset {
		return zero, &JobFailure{409, "裝置與伺服器的進度不同，請重新取得已接收位置。"}
	}
	n, e := io.CopyN(f, body, length)
	if e != nil {
		return zero, e
	}
	if e = f.Sync(); e != nil {
		return zero, e
	}
	saved := offset + n
	ready := saved == t.Size
	if _, e = sqlDb.DB().Exec("UPDATE finder_command_parts SET ready=?,received=? WHERE job=? AND ordinal=?", ready, saved, id, i); e != nil {
		return zero, e
	}
	if ready {
		copyWorkers.Lock()
		defer copyWorkers.Unlock()
		current, e := getCopy(u.ID, id)
		if e != nil {
			return zero, e
		}
		if current.State == "waiting" && jobInputReady(id) {
			if e = setCopyState(id, "queued", "", false); e != nil {
				return zero, e
			}
			launchCopyLocked(u.ID, id)
		}
	}
	return JobInput{Ordinal: i, Name: t.ToPath, Size: t.Size, Offset: saved, Ready: ready}, nil
}
