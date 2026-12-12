// Package jobs coordinates durable Finder work across filesystem delegates.
package jobs

import (
	"context"
	"encoding/json"
	"errors"

	"finder.local/backend/internal/policy"
)

var (
	ErrPaused       = errors.New("job paused at checkpoint")
	ErrCanceled     = errors.New("job canceled at checkpoint")
	ErrWaitingInput = errors.New("job waiting for input")
	// ErrReconcile keeps an item runnable when a possible publication must
	// be reconciled before a pause, cancellation, or terminal result.
	ErrReconcile = errors.New("job item requires journal reconciliation")
)

type Request struct {
	RequestID string `json:"requestId"`
	Kind      string `json:"kind"`
	Items     []Item `json:"items,omitempty"`
	Source    string `json:"source,omitempty"`
	Confirmed bool   `json:"confirmed,omitempty"`
	UndoJob   string `json:"undoJob,omitempty"`
	AutoName  bool   `json:"autoName,omitempty"`
}

type Item struct {
	FromSource string `json:"fromSource,omitempty"`
	FromPath   string `json:"fromPath,omitempty"`
	ToSource   string `json:"toSource,omitempty"`
	ToPath     string `json:"toPath,omitempty"`
	Options
}

type Options struct {
	ArchiveFormat     string   `json:"archiveFormat,omitempty"`
	ConflictPolicy    string   `json:"conflictPolicy,omitempty"`
	Alias             string   `json:"alias,omitempty"`
	TrashID           string   `json:"trashId,omitempty"`
	Tag               string   `json:"tag,omitempty"`
	Paths             []string `json:"paths,omitempty"`
	Enabled           *bool    `json:"enabled,omitempty"`
	Size              *int64   `json:"size,omitempty"`
	Directory         *bool    `json:"directory,omitempty"`
	ExistingDirectory bool     `json:"existingDirectory,omitempty"`
}

type Action struct {
	Token       string `json:"token,omitempty"`
	Choice      string `json:"choice,omitempty"`
	ApplyAll    bool   `json:"applyAll,omitempty"`
	Ordinal     *int64 `json:"ordinal,omitempty"`
	Destination string `json:"destination,omitempty"`
	RequestID   string `json:"requestId,omitempty"`
}

type Decision struct {
	Choice      string `json:"choice"`
	Fingerprint string `json:"fingerprint"`
	Source      string `json:"source,omitempty"`
	Path        string `json:"path,omitempty"`
}

// Conflict refers to one current collision. Fingerprint must identify the
// exact object and relevant revision that a later Decision would operate on.
// Class is a delegate-defined compatibility class for applyAll.
type Conflict struct {
	Source      string   `json:"source"`
	Path        string   `json:"path"`
	TargetKind  string   `json:"targetKind"`
	Choices     []string `json:"choices"`
	Fingerprint string   `json:"fingerprint"`
	Class       string   `json:"class,omitempty"`
}

type Progress struct {
	Copied, Total int64
	Known         bool
	Current       string
}

// UndoStep contains a reverse operation and the delegate's opaque identity
// evidence. Execute it only against the exact receipt's objects.
type UndoStep struct {
	Kind string          `json:"kind"`
	Item Item            `json:"item"`
	Data json.RawMessage `json:"data,omitempty"`
}

type Result struct {
	// State defaults to completed. Other final states are skipped, merged,
	// or failed. Failed can carry a publication and visible recovery path.
	State  string
	Copied int64
	// Published can describe partial effects even when the ordinal waits
	// for another decision or stops at a pause/cancel checkpoint.
	Published      bool
	Destination    *Item
	RecoveryPath   string
	RecoverySource string
	Reason         string
	Conflict       *Conflict
	Undo           *UndoStep
}

type Failure struct {
	Code         int
	Reason       string
	Retryable    bool
	Retargetable bool
	RetrySource  string
	RetryPath    string
}

func (f *Failure) Error() string { return f.Reason }

type Task struct {
	JobID      string
	Actor      policy.Principal
	Kind       string
	Ordinal    int64
	Item       Item
	AutoName   bool
	Recovering bool
	Canceling  bool
	GrantBound bool
	Decision   *Decision
	Undo       *UndoStep

	// Call at reversible boundaries. After starting an irreversible
	// publication the delegate must journal and reconcile its outcome before
	// honoring a pause/cancel. Progress never grants authorization.
	Checkpoint func(context.Context, Progress) error
	Authorize  func(context.Context, string, string, policy.Action) error
}

type Delegate func(context.Context, Task) (Result, error)
