package jobs

import (
	"context"
	"strings"
	"sync"
)

// Path is an absolute, canonical source-relative path.
type Path struct {
	Source string
	Name   string
}

type pathLocks struct {
	mu     sync.Mutex
	active []*pathLock
}

type pathLock struct {
	paths []Path
	done  chan struct{}
}

// LockPaths reserves all paths together, including overlaps with ancestors and
// descendants. Callers can therefore lock a move's two endpoints in either order.
func (e *Engine) LockPaths(ctx context.Context, paths ...Path) (func(), error) {
	return e.paths.lock(ctx, paths)
}

func (l *pathLocks) lock(ctx context.Context, paths []Path) (func(), error) {
	for ctx.Err() == nil {
		l.mu.Lock()
		var blocked <-chan struct{}
		for _, held := range l.active {
			if overlaps(held.paths, paths) {
				blocked = held.done
				break
			}
		}
		if blocked == nil {
			held := &pathLock{paths: paths, done: make(chan struct{})}
			l.active = append(l.active, held)
			l.mu.Unlock()
			return func() {
				l.mu.Lock()
				for i, candidate := range l.active {
					if candidate == held {
						l.active = append(l.active[:i], l.active[i+1:]...)
						break
					}
				}
				close(held.done)
				l.mu.Unlock()
			}, nil
		}
		l.mu.Unlock()
		select {
		case <-blocked:
		case <-ctx.Done():
		}
	}
	return nil, ctx.Err()
}

func overlaps(left, right []Path) bool {
	for _, a := range left {
		for _, b := range right {
			if a.Source == b.Source && (under(a.Name, b.Name) || under(b.Name, a.Name)) {
				return true
			}
		}
	}
	return false
}

func under(parent, child string) bool {
	return parent == child || parent == "/" || strings.HasPrefix(child, parent+"/")
}

func (e *Engine) LockInput(id string) func() {
	unlock, _ := e.inputs.lock(context.Background(), []Path{{Source: id, Name: "/"}})
	return unlock
}
