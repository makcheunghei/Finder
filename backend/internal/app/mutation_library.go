package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
)

type mutationMark struct {
	Favorite bool     `json:"favorite"`
	Tags     []string `json:"tags"`
	Alias    string   `json:"alias"`
}

type mutationMarkReceipt struct {
	Inode      string       `json:"inode"`
	Generation string       `json:"generation"`
	Before     mutationMark `json:"before"`
	After      mutationMark `json:"after"`
}

func (a *App) executeLibraryMutation(ctx context.Context, task jobs.Task) (jobs.Result, error) {
	item := task.Item
	var receipt mutationReceipt
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		current, err := loadMutationReceipt(ctx, tx, task)
		if err != nil {
			return err
		}
		if current.Mark != nil {
			receipt = current
			return nil
		}
		if err := mutationCommitState(ctx, tx, task); err != nil {
			return err
		}
		if err := authorizeMutationMark(ctx, task, task.Kind); err != nil {
			return err
		}
		info, err := a.workspaceStat(item.FromSource, item.FromPath)
		if err != nil {
			return err
		}
		gen := workspaceGeneration(info.Identity)
		if gen == "" {
			return errWorkspaceIdentity
		}
		if task.Kind != "tag" && !info.Mode.IsDir() {
			return mutationFailure(http.StatusBadRequest, "Finder shortcuts require a directory")
		}
		inode := strconv.FormatUint(info.Identity.Inode, 10)
		before, err := readMutationMark(ctx, tx, task, inode, gen)
		if err != nil {
			return err
		}
		after, err := changeMutationMark(task, before)
		if err != nil {
			return err
		}
		// Verify the path hasn't rebound before committing the inode-keyed
		// mark. A later external move keeps the library entry on the inode.
		live, err := a.workspaceStat(item.FromSource, item.FromPath)
		if err != nil || !live.Identity.Same(info.Identity) {
			return errConflict
		}
		if err := writeMutationMark(ctx, tx, task, inode, gen, after); err != nil {
			return err
		}
		receipt.Mark = &mutationMarkReceipt{Inode: inode, Generation: gen, Before: before, After: after}
		return writeMutationReceipt(ctx, tx, task, receipt)
	})
	if err != nil {
		return jobs.Result{}, err
	}
	if sameMutationMark(receipt.Mark.Before, receipt.Mark.After) {
		return jobs.Result{}, nil
	}
	raw, err := json.Marshal(receipt.Mark)
	if err != nil {
		return jobs.Result{}, err
	}
	return jobs.Result{Undo: &jobs.UndoStep{Kind: task.Kind, Item: item, Data: raw}}, nil
}

func authorizeMutationMark(ctx context.Context, task jobs.Task, kind string) error {
	action := policy.View
	if kind == "tag" {
		action |= policy.Modify
	}
	return mutationAuthorize(ctx, task, task.Item.FromSource, task.Item.FromPath, action)
}

func readMutationMark(ctx context.Context, tx *sql.Tx, task jobs.Task, inode, generation string) (mutationMark, error) {
	mark := mutationMark{Tags: []string{}}
	var tags string
	err := tx.QueryRowContext(ctx, `
SELECT favorite,tags,alias FROM finder_library WHERE user_id=? AND source_name=? AND inode=? AND generation=?
`, task.Actor.UserID, task.Item.FromSource, inode, generation).Scan(&mark.Favorite, &tags, &mark.Alias)
	if errors.Is(err, sql.ErrNoRows) {
		return mark, nil
	}
	if err != nil {
		return mark, err
	}
	err = json.Unmarshal([]byte(tags), &mark.Tags)
	return mark, err
}

func writeMutationMark(ctx context.Context, tx *sql.Tx, task jobs.Task, inode, generation string, mark mutationMark) error {
	tags, err := json.Marshal(mark.Tags)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO finder_library(user_id,source_name,inode,generation,path,favorite,tags,alias)
VALUES (?,?,?,?,?,?,?,?)
ON CONFLICT (user_id,source_name,inode,generation) DO UPDATE SET
    path=excluded.path,favorite=excluded.favorite,tags=excluded.tags,alias=excluded.alias
`, task.Actor.UserID, task.Item.FromSource, inode, generation, task.Item.FromPath, mark.Favorite, string(tags), mark.Alias)
	return err
}

func changeMutationMark(task jobs.Task, before mutationMark) (mutationMark, error) {
	after := before
	switch task.Kind {
	case "pin":
		after.Favorite = true
	case "unpin":
		after.Favorite = false
	case "shortcut":
		if !before.Favorite {
			return mutationMark{}, mutationFailure(http.StatusConflict, "directory is not pinned")
		}
		if !validMutationLabel(task.Item.Alias) {
			return mutationMark{}, mutationFailure(http.StatusBadRequest, "invalid shortcut name")
		}
		after.Alias = task.Item.Alias
	case "tag":
		tag := task.Item.Tag
		if strings.TrimSpace(tag) == "" || !validMutationLabel(tag) {
			return mutationMark{}, mutationFailure(http.StatusBadRequest, "invalid tag")
		}
		i := slices.Index(before.Tags, tag)
		if task.Item.Enabled == nil || *task.Item.Enabled {
			if i < 0 {
				after.Tags = append(slices.Clone(before.Tags), tag)
			}
		} else if i >= 0 {
			after.Tags = slices.Delete(slices.Clone(before.Tags), i, i+1)
		}
	}
	return after, nil
}

func validMutationLabel(value string) bool {
	return len(value) <= 256 && utf8.ValidString(value) && !strings.ContainsFunc(value, unicode.IsControl)
}

func sameMutationMark(a, b mutationMark) bool {
	return a.Favorite == b.Favorite && a.Alias == b.Alias && slices.Equal(a.Tags, b.Tags)
}
