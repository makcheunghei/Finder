package state

import (
	"encoding/json"
	"fmt"
	"time"
)

// An immediate Undo is itself a persisted command. It must not accidentally undo
// an older deletion while the new deletion is still being acknowledged.
func wakeFinderUndos(parent string) {
	rows, e := sqlDb.DB().Query("SELECT j.owner,j.id,d.parent FROM finder_copies j JOIN finder_job_dependencies d ON d.job=j.id WHERE j.state='waitingJob' AND (?='' OR d.parent=?)", parent, parent)
	if e != nil {
		return
	}
	type waiting struct {
		owner      uint64
		id, parent string
	}
	var jobs []waiting
	for rows.Next() {
		var w waiting
		if rows.Scan(&w.owner, &w.id, &w.parent) == nil {
			jobs = append(jobs, w)
		}
	}
	rows.Close()
	for _, w := range jobs {
		activateFinderUndo(w.owner, w.id, w.parent)
	}
}
func activateFinderUndo(owner uint64, id, parent string) {
	copyWorkers.Lock()
	defer copyWorkers.Unlock()
	child, e := getCopy(owner, id)
	if e != nil || child.State != "waitingJob" {
		return
	}
	prior, e := getCopy(owner, parent)
	if e != nil {
		return
	}
	if prior.State != "completed" && prior.State != "cancelled" && prior.State != "failed" {
		return
	}
	u, e := GetUserByID(owner)
	if e != nil {
		_ = setCopyState(id, "failed", ErrFinderPermission.Error(), false)
		return
	}
	items, e := undoTargets(&u, parent)
	if e != nil {
		return
	}
	for i := range items {
		t, err := getTrash(items[i].TrashID)
		if err != nil {
			return
		}
		items[i].FromSource, items[i].ToSource, items[i].FromPath, items[i].ToPath = t.Source, t.Source, t.Path, t.Path
	}
	data, e := json.Marshal(items)
	if e != nil {
		return
	}
	tx, e := sqlDb.DB().Begin()
	if e != nil {
		return
	}
	defer rollbackFinderTx(tx)
	status := "queued"
	if len(items) == 0 {
		status = "completed"
	}
	if _, e = tx.Exec("UPDATE finder_copies SET spec=?,state=?,total=?,updated=? WHERE id=? AND owner=?", string(data), status, len(items), time.Now().UnixMilli(), id, fmt.Sprint(owner)); e != nil {
		return
	}
	for i, t := range items {
		if _, e = tx.Exec("INSERT INTO finder_copy_parts(job,ordinal) VALUES(?,?)", id, i); e != nil {
			return
		}
		if _, e = tx.Exec("INSERT INTO finder_command_parts(job,ordinal,trash_id,ready) VALUES(?,?,?,1)", id, i, t.TrashID); e != nil {
			return
		}
	}
	if e = tx.Commit(); e == nil && status == "queued" {
		launchCopyLocked(owner, id)
	}
}
