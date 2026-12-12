// Package search maintains a disposable filename index over configured sources.
package search

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Entry is an indexed candidate. Path is canonical and relative to the source
// root, with a leading slash. Device and Inode are hints for a live identity check.
type Entry struct {
	Path          string
	Device, Inode uint64
	DirChanged    time.Time
}

// Walk emits entries under directory, including its own directory identity.
// The adapter confines traversal to the configured source.
type Walk func(ctx context.Context, directory string, emit func(Entry) error) error

type sourceState struct {
	walk         Walk
	attempted    chan struct{}
	initialErr   error
	lastOnDemand time.Time // protected by Index.write
}

var ErrUnknownSource = errors.New("unknown index source")

type Index struct {
	reader, writer *sql.DB
	life           context.Context
	cancel         context.CancelFunc
	sources        map[string]*sourceState
	write          chan struct{}
	report         func(error)

	mu        sync.Mutex
	closed    bool
	active    sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

// Open starts an initial pass and subsequent reconciliations. The caller owns
// the source handles and must close the Index before releasing those handles.
func Open(ctx context.Context, filename string, sources map[string]Walk, period time.Duration, report func(error)) (*Index, error) {
	if period <= 0 {
		return nil, errors.New("invalid search reconciliation period")
	}
	filename, err := filepath.Abs(filename)
	if err != nil {
		return nil, err
	}
	if err := prepareFile(filename); err != nil {
		return nil, err
	}
	uri := (&url.URL{Scheme: "file", Path: filename}).String()
	options := url.Values{"_pragma": {"busy_timeout(5000)", "trusted_schema(0)"}}
	writer, err := sql.Open("sqlite", uri+"?"+options.Encode()+"&_txlock=immediate&mode=rw")
	if err != nil {
		return nil, err
	}
	writer.SetMaxOpenConns(1)
	var journal string
	if err := writer.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal); err != nil {
		writer.Close()
		return nil, err
	}
	if journal != "wal" {
		writer.Close()
		return nil, fmt.Errorf("search index journal mode is %q", journal)
	}
	if err := initialize(ctx, writer); err != nil {
		writer.Close()
		return nil, err
	}
	reader, err := sql.Open("sqlite", uri+"?"+options.Encode()+"&mode=ro")
	if err != nil {
		writer.Close()
		return nil, err
	}
	reader.SetMaxOpenConns(8)
	if err := reader.PingContext(ctx); err != nil {
		reader.Close()
		writer.Close()
		return nil, err
	}
	// The Open context bounds setup. The owning App bounds worker lifetime.
	life, cancel := context.WithCancel(context.Background())
	idx := &Index{
		reader: reader, writer: writer, life: life, cancel: cancel,
		sources: make(map[string]*sourceState, len(sources)), write: make(chan struct{}, 1), report: report,
	}
	names := make([]string, 0, len(sources))
	for name, walk := range sources {
		idx.sources[name] = &sourceState{walk: walk, attempted: make(chan struct{})}
		names = append(names, name)
	}
	slices.Sort(names)
	if len(names) != 0 {
		idx.active.Add(1)
		go idx.run(names, period)
	}
	return idx, nil
}

func prepareFile(filename string) error {
	dir := filepath.Dir(filename)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("search index needs a private directory")
	}
	f, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		return f.Close()
	}
	if !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err = os.Lstat(filename)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return errors.New("search index needs a private regular file")
	}
	return nil
}

func (idx *Index) begin(ctx context.Context) (context.Context, func(), error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.closed {
		return nil, nil, fs.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	idx.active.Add(1)
	request, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(idx.life, cancel)
	return request, func() {
		stop()
		cancel()
		idx.active.Done()
	}, nil
}

func (idx *Index) Close() error {
	idx.closeOnce.Do(func() {
		idx.mu.Lock()
		idx.closed = true
		idx.cancel()
		idx.mu.Unlock()
		idx.active.Wait()
		idx.closeErr = errors.Join(idx.reader.Close(), idx.writer.Close())
	})
	return idx.closeErr
}

func (idx *Index) run(names []string, period time.Duration) {
	defer idx.active.Done()
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		for _, name := range names {
			if idx.life.Err() != nil {
				return
			}
			if err := idx.reconcile(idx.life, name); err != nil && idx.life.Err() == nil && idx.report != nil {
				idx.report(fmt.Errorf("scan search source %q: %w", name, err))
			}
		}
		ticker.Reset(period)
		select {
		case <-idx.life.Done():
			return
		case <-ticker.C:
		}
	}
}

func (idx *Index) wait(ctx context.Context, name string) error {
	state, ok := idx.sources[name]
	if !ok {
		return ErrUnknownSource
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-state.attempted:
		idx.mu.Lock()
		defer idx.mu.Unlock()
		return state.initialErr
	}
}
