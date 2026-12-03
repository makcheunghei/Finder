package state

import "database/sql"

type FinderJobItem struct {
	Ordinal  int    `json:"ordinal"`
	Source   string `json:"source"`
	Path     string `json:"path"`
	ToSource string `json:"toSource,omitempty"`
	ToPath   string `json:"toPath,omitempty"`
	State    string `json:"state"`
	TrashID  string `json:"-"`
	Error    bool   `json:"-"`
}
type FinderJobPage struct {
	Items []FinderJobItem `json:"items"`
	Next  *int            `json:"next"`
}

func FinderJobItems(owner uint64, id string, first int) (FinderJobPage, error) {
	page := FinderJobPage{Items: []FinderJobItem{}}
	if first < 0 {
		return page, ErrFinderPath
	}
	j, e := getCopy(owner, id)
	if e != nil {
		return page, e
	}
	rows, e := sqlDb.DB().Query("SELECT p.ordinal,p.finished,COALESCE(NULLIF(t.destination,''),c.destination),COALESCE(t.outcome,''),COALESCE(c.trash_id,'') FROM finder_copy_parts p LEFT JOIN finder_command_parts c ON p.job=c.job AND p.ordinal=c.ordinal LEFT JOIN finder_transfer_parts t ON t.job=p.job AND t.ordinal=p.ordinal WHERE p.job=? AND p.ordinal>=? ORDER BY p.ordinal LIMIT 101", id, first)
	if e != nil {
		return page, e
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var done bool
		var dest sql.NullString
		var outcome, trashID string
		if e = rows.Scan(&i, &done, &dest, &outcome, &trashID); e != nil {
			return page, e
		}
		if len(page.Items) == 100 {
			page.Next = &i
			break
		}
		if i >= len(j.targets) {
			return page, ErrFinderPath
		}
		t := j.targets[i]
		src, p := t.FromSource, t.FromPath
		if p == "" {
			src, p = t.ToSource, t.ToPath
		}
		status := "queued"
		switch {
		case done && outcome != "":
			status = outcome
		case done:
			status = "completed"
		case j.State == "cancelled":
			status = "cancelled"
		case j.State == "failed" && i == j.Ordinal:
			status = "failed"
		case i == j.Completed && j.State != "failed":
			status = j.State
		}
		if dest.String != "" {
			t.ToPath = dest.String
		}
		if !done {
			trashID = ""
		}
		page.Items = append(page.Items, FinderJobItem{Ordinal: i, Source: src, Path: p, ToSource: t.ToSource,
			ToPath: t.ToPath, State: status, TrashID: trashID, Error: status == "failed"})
	}
	return page, rows.Err()
}
