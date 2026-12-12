// Package trash journals recoverable same-volume moves between a source and its private vault.
package trash

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"time"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
)

var (
	ErrForbidden = errors.New("trash action denied")
	ErrNotFound  = errors.New("trash item not found")
	ErrConflict  = errors.New("trash object changed or destination occupied")
	ErrUncertain = errors.New("trash rename outcome needs reconciliation")
	ErrPending   = errors.New("trash receipt is pending")
)

type Key struct {
	JobID   string
	Ordinal int64
	Purpose string
}

func (k Key) value() (string, error) {
	if k.JobID == "" || len(k.JobID) > 128 || k.Ordinal < 0 || len(k.Purpose) > 4096 {
		return "", ErrForbidden
	}
	raw, err := json.Marshal(k)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

type Service struct {
	DB      *store.DB
	Sources map[string]*source.Source
	Now     func() time.Time

	// Fault can interrupt a synthetic operation at a durable boundary.
	Fault func(Point) error
}

type Point string

const (
	AfterPlan    Point = "after-plan"
	BeforeRename Point = "before-rename"
	AfterRename  Point = "after-rename"
	AfterSync    Point = "after-sync"
)

func (s Service) at(point Point) error {
	if s.Fault == nil {
		return nil
	}
	return s.Fault(point)
}

func (s Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

type PutRequest struct {
	Key
	OwnerID        string
	Source         string
	Path           string
	Expected       *source.WriteInfo
	ExpectedParent *source.WriteInfo
	Authorize      func(path string, action policy.Action) error
}

type RestoreRequest struct {
	Key
	OwnerID        string
	TrashID        string
	ToPath         string
	Choice         string
	Fingerprint    string
	Expected       *source.WriteInfo
	ExpectedParent *source.WriteInfo
	Authorize      func(path string, action policy.Action) error
}

type Entry struct {
	ID           string
	ReplacedID   string
	OwnerID      string
	Source       string
	OriginalPath string
	Path         string
	Size         int64
	IsDir        bool
	Skipped      bool
	Metadata     source.WriteInfo
	Parent       source.WriteInfo

	state    string
	vault    string
	recorded bool
}

type Conflict struct {
	Source          string
	Path            string
	TargetKind      string
	Fingerprint     string
	Choices         []string
	RecoveryPath    string
	RecoveryTrashID string
}

func (c *Conflict) Error() string {
	if c.RecoveryTrashID != "" {
		return "destination changed during rename; the displaced object is available in Trash"
	}
	return ErrConflict.Error()
}
func (*Conflict) Unwrap() error { return ErrConflict }

type MissingParent struct {
	Source string
	Path   string
}

func (*MissingParent) Error() string { return "restore parent is missing or is not a directory" }

type RetryRestore struct {
	Source string
	Path   string
}

func (*RetryRestore) Error() string { return "restore destination was occupied during publication" }

// Fingerprint identifies the authorized leaf revision, without an OS device
// number that may change on restart.
func Fingerprint(info source.WriteInfo) string {
	info.Identity.Device = 0
	raw, _ := json.Marshal(info)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func stableObject(a, b source.WriteInfo) bool {
	return a.Mode.Type() == b.Mode.Type() && a.Identity.Same(b.Identity)
}

func liveObject(a, b source.WriteInfo) bool {
	return a.Mode.Type() == b.Mode.Type() && a.Identity.Inode != 0 &&
		a.Identity.Inode == b.Identity.Inode && a.Identity.Device == b.Identity.Device &&
		(!(a.Identity.Known() || b.Identity.Known()) || a.Identity.Same(b.Identity))
}

func sameRevision(a, b source.WriteInfo, live bool) bool {
	matches := stableObject(a, b)
	if live {
		matches = liveObject(a, b)
	} else if !a.Identity.Known() && !b.Identity.Known() {
		matches = a.Identity.Inode != 0 && a.Identity.Inode == b.Identity.Inode
	}
	return matches && Fingerprint(a) == Fingerprint(b)
}

func sameRenamedObject(a, b source.WriteInfo, fresh bool) bool {
	return matchesObject(a, b, fresh) && a.Mode == b.Mode && a.Size == b.Size &&
		a.Links == b.Links && a.Modified.Equal(b.Modified)
}

func sameDirectory(a, b source.WriteInfo, fresh bool) bool {
	if !a.Mode.IsDir() || !b.Mode.IsDir() {
		return false
	}
	if fresh || !a.Identity.Known() && !b.Identity.Known() {
		return a.SameObject(b)
	}
	return a.Identity.Same(b.Identity)
}

func validObject(info source.WriteInfo) bool {
	return info.Mode.IsRegular() || info.Mode.IsDir() || info.Mode&fs.ModeSymlink != 0
}

func canonicalItem(name string) bool {
	canonical, err := policy.CanonicalPath(name)
	return err == nil && canonical == name && name != "/"
}
