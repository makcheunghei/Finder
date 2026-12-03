package state

import (
	"errors"
	"sync"
)

// FinderMutationBarrier coordinates the compare-and-replace step with Finder
// mutations inside one backend process. Stage uploads before taking this lock.
var FinderMutationBarrier sync.RWMutex

var ErrFinderMutationBusy = errors.New("another Finder write is committing")
