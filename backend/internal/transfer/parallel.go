package transfer

import (
	"runtime"
	"sync"
)

// treeWorkers lets recursive traversals borrow workers without letting a
// parent block waiting for a worker that is itself waiting for a child.
type treeWorkers chan struct{}

func newTreeWorkers() treeWorkers {
	return make(treeWorkers, min(7, runtime.GOMAXPROCS(0)-1))
}

func (workers treeWorkers) each(count int, visit func(int) error) error {
	if count == 0 {
		return nil
	}
	if count == 1 || cap(workers) == 0 {
		for i := range count {
			if err := visit(i); err != nil {
				return err
			}
		}
		return nil
	}
	var wait sync.WaitGroup
	results := make([]error, count)
	for i := range count {
		select {
		case workers <- struct{}{}:
			wait.Go(func() {
				results[i] = visit(i)
				<-workers
			})
		default:
			if err := visit(i); err != nil {
				results[i] = err
				wait.Wait()
				return firstTreeError(results)
			}
		}
	}
	wait.Wait()
	return firstTreeError(results)
}

func firstTreeError(results []error) error {
	for _, err := range results {
		if err != nil {
			return err
		}
	}
	return nil
}
