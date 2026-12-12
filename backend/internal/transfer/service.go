package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"strings"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/trash"
	"golang.org/x/sys/unix"
)

// Observer sees exact operation boundaries. The server supplies no observer.
type Observer interface {
	Reached(Point) error
}

type Point string

const (
	AfterStage   Point = "F1"
	AfterPublish Point = "F2"
	AfterPark    Point = "F3"
	BeforeVerify Point = "F4"
	AfterVerify  Point = "F5"
)

type Service struct {
	DB      *store.DB
	Sources map[string]*source.Source
	Trash   trash.Service
	Observe Observer
	Refresh func(context.Context) error
}

type operation struct {
	s        Service
	t        jobs.Task
	branch   string
	p        plan
	src, dst *source.Source
}

func (s Service) Run(ctx context.Context, t jobs.Task) (jobs.Result, error) {
	if t.Kind != "copy" && t.Kind != "move" && t.Kind != "rename" {
		return jobs.Result{}, failure(http.StatusBadRequest, "invalid transfer action")
	}
	if t.Undo != nil {
		return s.undo(ctx, t)
	}
	res, err := s.run(ctx, t, ".", nil)
	if res.Published {
		item := t.Item
		if res.Destination != nil {
			item = *res.Destination
		}
		res.Undo = &jobs.UndoStep{Kind: t.Kind, Item: item, Data: undoReference(t)}
	}
	return res, err
}

func (s Service) run(ctx context.Context, t jobs.Task, branch string, expected *undoEntry) (jobs.Result, error) {
	p, err := s.load(ctx, t, branch)
	if err != nil {
		return jobs.Result{}, err
	}
	o := operation{s: s, t: t, branch: branch, p: p, src: s.Sources[t.Item.FromSource], dst: s.Sources[t.Item.ToSource]}
	if p.Phase == done {
		return o.result(), nil
	}
	if o.src == nil || o.dst == nil || o.dst.ReadOnly || o.move() && o.src.ReadOnly ||
		!validPath(t.Item.FromPath) || !validPath(t.Item.ToPath) {
		return jobs.Result{}, failure(http.StatusForbidden, "transfer source or destination unavailable")
	}
	if p.Phase == merging {
		return o.merge(ctx)
	}
	if p.Phase == preparing {
		if err := o.discardStage(context.WithoutCancel(ctx)); err != nil {
			return jobs.Result{}, err
		}
		o.p = plan{}
	}
	if o.p.Phase == waiting {
		o.p = plan{}
	}
	if o.p.Phase != "" {
		return o.resume(ctx)
	}
	if err := o.checkpoint(ctx, 0); err != nil {
		return jobs.Result{}, err
	}
	return o.start(ctx, expected)
}

func (o *operation) start(ctx context.Context, expected *undoEntry) (jobs.Result, error) {
	from, err := openPoint(o.src, source.FilesArea, o.t.Item.FromPath)
	if err != nil {
		return jobs.Result{}, pathFailure(err)
	}
	defer from.dir.Close()
	to, err := openPoint(o.dst, source.FilesArea, o.t.Item.ToPath)
	if err != nil {
		return jobs.Result{}, pathFailure(err)
	}
	defer to.dir.Close()
	o.p.From, o.p.To = o.t.Item.FromPath, o.t.Item.ToPath
	o.p.FromParent, err = from.dir.Self()
	if err != nil {
		return jobs.Result{}, err
	}
	o.p.ToParent, err = to.dir.Self()
	if err != nil {
		return jobs.Result{}, err
	}
	o.p.Origin, err = from.dir.Stat(from.name)
	if err != nil {
		return jobs.Result{}, pathFailure(err)
	}
	o.p.Direct = o.move() && o.t.Item.FromSource == o.t.Item.ToSource && from.dir.SameMount(to.dir)
	if err := o.authorize(ctx, o.p.From, o.p.To); err != nil {
		return jobs.Result{}, err
	}
	if expected != nil {
		if !stableRevision(expected.Destination, o.p.Origin) || !stableObject(expected.Directory, o.p.FromParent) {
			return jobs.Result{}, failure(http.StatusConflict, "published item changed before undo")
		}
		if err := expected.Tree.verify(ctx, from, expected.Staged, true, expected.Staged, false); err != nil {
			return jobs.Result{}, failure(http.StatusConflict, "published tree changed before undo")
		}
	}
	if o.t.Item.FromSource == o.t.Item.ToSource && strings.HasPrefix(o.p.To, o.p.From+"/") {
		return jobs.Result{}, failure(http.StatusBadRequest, "destination is inside the source directory")
	}
	// Aliased source configurations also cannot transfer a directory into itself.
	if o.p.Origin.Mode.IsDir() && from.dir.SameMount(to.dir) {
		if err := checkAncestry(o.dst, o.p.To, o.p.Origin); err != nil {
			return jobs.Result{}, err
		}
	}
	if o.move() && !o.p.Origin.Identity.Known() {
		return jobs.Result{}, failure(http.StatusConflict, "source does not expose a recoverable inode identity")
	}
	collision, err := o.choose(ctx, &to)
	if err != nil {
		return jobs.Result{}, err
	}
	if collision.Conflict != nil {
		return o.rememberConflict(ctx, *collision.Conflict)
	}
	if collision.State != "" {
		return collision, nil
	}
	if o.p.Phase == merging {
		return o.merge(ctx)
	}
	if o.p.Direct {
		if err := o.snapshot(ctx, from); err != nil {
			return jobs.Result{}, err
		}
	} else {
		if err := o.stage(ctx, from); err != nil {
			return jobs.Result{}, err
		}
	}
	o.p.Phase = ready
	if err := o.save(ctx); err != nil {
		return jobs.Result{}, err
	}
	if !o.p.Direct {
		if err := o.at(AfterStage); err != nil {
			return jobs.Result{}, err
		}
	}
	return o.resume(ctx)
}

func (o *operation) authorize(ctx context.Context, from, to string) error {
	fromRights := policy.View | policy.Delete
	if !o.move() {
		fromRights = policy.View | policy.Download
	} else if !o.p.Direct {
		fromRights |= policy.Download
	}
	if err := o.authorizePath(ctx, o.t.Item.FromSource, from, fromRights); err != nil {
		return err
	}
	return o.authorizePath(ctx, o.t.Item.ToSource, to, policy.View|policy.Create)
}

func (o *operation) authorizePath(ctx context.Context, disk, name string, action policy.Action) error {
	if o.t.Authorize != nil {
		if err := o.t.Authorize(ctx, disk, name, action); err != nil {
			return failure(http.StatusForbidden, "transfer path access was revoked")
		}
	}
	return nil
}

func (o *operation) choose(ctx context.Context, to *point) (jobs.Result, error) {
	target, occupied, err := statExists(*to)
	if err != nil {
		return jobs.Result{}, err
	}
	if !occupied {
		if d := o.t.Decision; d != nil && d.Choice == "replace" && strings.HasPrefix(d.Fingerprint, o.conflictPrefix(o.p.To)) {
			return jobs.Result{}, failure(http.StatusConflict, "approved replacement target disappeared")
		}
		return jobs.Result{}, nil
	}
	c := o.conflict(ctx, o.p.To, target)
	choice := o.t.Item.ConflictPolicy
	switch choice {
	case "rename":
		choice = "keepBoth"
	case "overwrite":
		choice = "replace"
	}
	if o.t.AutoName || o.t.Kind == "copy" && o.t.Item.FromSource == o.t.Item.ToSource && o.p.From == o.p.To {
		choice = "keepBoth"
	}
	if d := o.t.Decision; d != nil && d.Fingerprint == c.Fingerprint {
		choice = d.Choice
	}
	same := o.p.Origin.SameObject(target) && o.move()
	switch choice {
	case "skip":
		o.p.Phase, o.p.Outcome = done, "skipped"
		return o.result(), o.save(ctx)
	case "keepBoth":
		next, err := pickName(*to, o.p.Origin.Mode.IsDir(), "")
		if err != nil {
			return jobs.Result{}, err
		}
		to.name, o.p.To = next, path.Join(path.Dir(o.p.To), next)
		return jobs.Result{}, o.authorize(ctx, o.p.From, o.p.To)
	case "replace":
		// An interactive decision binds to the exact edition the client saw.
		if !same && hasChoice(c, "replace") && (o.t.Decision == nil || o.t.Decision.Fingerprint == c.Fingerprint) {
			o.p.Replace = &target
			return jobs.Result{}, nil
		}
	case "merge":
		if !same && hasChoice(c, "merge") && (o.t.Decision == nil || o.t.Decision.Fingerprint == c.Fingerprint) {
			return jobs.Result{}, o.planMerge(ctx, target)
		}
	}
	return jobs.Result{Conflict: &c}, nil
}

func (o *operation) rememberConflict(ctx context.Context, c jobs.Conflict) (jobs.Result, error) {
	if o.branch != "." {
		o.p.Phase = waiting
		o.p.Tree = manifest{}
		o.p.Replace = nil
		if err := o.save(ctx); err != nil {
			return jobs.Result{}, err
		}
	}
	return jobs.Result{Conflict: &c}, nil
}

func (o *operation) conflict(ctx context.Context, name string, info source.WriteInfo) jobs.Conflict {
	choices := []string{"skip", "keepBoth"}
	kind := "file"
	if info.Mode.IsDir() {
		kind = "directory"
		if o.p.Origin.Mode.IsDir() && !o.p.Origin.SameObject(info) {
			choices = append(choices, "merge")
		}
	} else if info.Mode&fs.ModeSymlink != 0 {
		kind = "symlink"
	}
	if info.Identity.Known() && !o.p.Origin.SameObject(info) &&
		o.authorizePath(ctx, o.t.Item.ToSource, name, policy.Create|policy.Modify|policy.Delete) == nil {
		choices = append(choices, "replace")
	}
	class := kind
	if o.p.Origin.Mode.IsDir() {
		class += "/directory"
	} else {
		class += "/file"
	}
	return jobs.Conflict{Source: o.t.Item.ToSource, Path: name, TargetKind: kind, Choices: choices,
		Fingerprint: o.conflictPrefix(name) + trash.Fingerprint(info),
		Class:       "transfer/" + class}
}

func (o *operation) conflictPrefix(name string) string {
	h := sha256.New()
	for _, part := range []string{o.t.Item.FromSource, o.p.From, o.t.Item.ToSource, name} {
		writeDigestField(h, []byte(part))
	}
	return hex.EncodeToString(h.Sum(nil)) + "/"
}

func hasChoice(c jobs.Conflict, wanted string) bool {
	for _, choice := range c.Choices {
		if choice == wanted {
			return true
		}
	}
	return false
}

func pickName(p point, dir bool, label string) (string, error) {
	ext := path.Ext(p.name)
	if dir || ext == p.name {
		ext = ""
	}
	base := strings.TrimSuffix(p.name, ext)
	for n := 1; n <= 1000; n++ {
		suffix := fmt.Sprintf(" %d%s", n+1, ext)
		if label != "" {
			suffix = fmt.Sprintf(" (%s%d)%s", label, n, ext)
		}
		// Leave room for a suffix on a component at the POSIX name limit.
		stem := trimName(base, 255-len(suffix))
		name := stem + suffix
		if _, exists, err := statExists(point{p.dir, name}); err != nil {
			return "", err
		} else if !exists {
			return name, nil
		}
	}
	return "", failure(http.StatusConflict, "no available transfer name")
}

func trimName(name string, limit int) string {
	if len(name) <= limit {
		return name
	}
	for limit > 0 && name[limit]&0xc0 == 0x80 {
		limit--
	}
	return name[:limit]
}

func validPath(name string) bool {
	canonical, err := policy.CanonicalPath(name)
	return err == nil && canonical == name && name != "/"
}

func checkAncestry(disk *source.Source, target string, original source.WriteInfo) error {
	for parent := path.Dir(target); ; parent = path.Dir(parent) {
		dir, err := disk.OpenWriteDir(source.FilesArea, relativePath(parent))
		if err != nil {
			return pathFailure(err)
		}
		info, err := dir.Self()
		dir.Close()
		if err != nil {
			return err
		}
		if original.SameObject(info) {
			return failure(http.StatusBadRequest, "destination is inside the source directory")
		}
		if parent == "/" {
			return nil
		}
	}
}

func (o *operation) refresh(ctx context.Context) error {
	if o.s.Refresh != nil {
		return o.s.Refresh(ctx)
	}
	return nil
}

func (o *operation) move() bool                     { return o.t.Kind != "copy" }
func (o *operation) save(ctx context.Context) error { return o.s.save(ctx, o.t, o.branch, o.p) }

func (o *operation) checkpoint(ctx context.Context, n int64) error {
	if o.t.Canceling {
		return jobs.ErrCanceled
	}
	if o.t.Checkpoint != nil {
		return o.t.Checkpoint(ctx, jobs.Progress{Copied: n, Current: o.t.Item.FromPath})
	}
	return ctx.Err()
}

func (o *operation) stagePoint() (point, error) {
	return openPoint(o.dst, source.StageArea, journalKey(o.t, o.branch))
}

func (o *operation) parkPoint() (point, error) {
	return openPoint(o.src, source.ParkArea, journalKey(o.t, o.branch))
}

func (o *operation) at(p Point) error {
	if o.s.Observe != nil {
		return o.s.Observe.Reached(p)
	}
	return nil
}

func stableObject(want, have source.WriteInfo) bool {
	return want.Identity.Same(have.Identity) && want.Mode.Type() == have.Mode.Type()
}

func stableRevision(want, have source.WriteInfo) bool {
	want.Identity.Device = have.Identity.Device
	return want.SameRevision(have)
}

func stableMoved(want, have source.WriteInfo) bool {
	return stableObject(want, have) && samePayloadMetadata(want, have)
}

func failure(code int, reason string) error { return &jobs.Failure{Code: code, Reason: reason} }

func pathFailure(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return failure(http.StatusNotFound, "transfer source or parent is missing")
	case errors.Is(err, unix.EXDEV):
		return failure(http.StatusConflict, "transfer encountered an unexpected nested mount")
	case errors.Is(err, fs.ErrPermission), errors.Is(err, unix.ELOOP):
		return errors.Join(failure(http.StatusForbidden, "transfer cannot access this path"), err)
	case errors.Is(err, errChanged), errors.Is(err, unix.ESTALE):
		return failure(http.StatusConflict, "transfer object or parent changed")
	default:
		return err
	}
}
