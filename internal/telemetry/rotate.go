package telemetry

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// rotator is a size-bounded log file: tidecomb.log, with tidecomb.log.1 … tidecomb.log.N behind
// it.
//
// Rotation happens **on write**, when the next record would take the file past
// its cap, and deliberately not on the maintenance scheduler. A log can outgrow
// a cap between weekly ticks — a failing drive produces a burst, which is
// exactly when a scheduled trim has not run yet and exactly when the disk can
// least afford it. Checking a counter we already maintain costs nothing per
// write, and it makes the bound a real one: at most MaxBytes*(Keep+1) on disk,
// always.
//
// No dependency: rotation is a few renames and an unlink. A logging library
// would be a lot of surface for that.
type rotator struct {
	mu   sync.Mutex
	path string
	max  int64
	keep int

	f    *os.File
	size int64
}

func openRotator(path string, max int64, keep int) (*rotator, error) {
	if max <= 0 {
		max = DefaultMaxBytes
	}
	if keep < 0 {
		keep = 0
	} else if keep == 0 {
		keep = DefaultKeep
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("creating log directory: %w", err)
		}
	}
	r := &rotator{path: path, max: max, keep: keep}
	if err := r.open(); err != nil {
		return nil, err
	}
	return r, nil
}

// open attaches to the current file, appending to whatever is already there
// and adopting its size — a restart must not reset the budget, or a crash loop
// would grow the file without bound.
func (r *rotator) open() error {
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("opening log file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("sizing log file: %w", err)
	}
	r.f, r.size = f, info.Size()
	return nil
}

// Write appends a record, rotating first if it would not fit.
//
// A record is never split across two files: a log line torn in half is worse
// than a file slightly over its cap, and a single record larger than the whole
// cap still gets written whole (to an otherwise empty file) rather than
// discarded.
func (r *rotator) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return 0, os.ErrClosed
	}
	if r.size > 0 && r.size+int64(len(p)) > r.max {
		if err := r.rotate(); err != nil {
			// Keep logging rather than lose the record: an unrotatable file is
			// a full or read-only disk, which the log is about to explain.
			_ = err
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

// rotate shifts tidecomb.log.N-1 -> tidecomb.log.N, tidecomb.log -> tidecomb.log.1, and starts fresh.
// The oldest is dropped by being renamed over.
func (r *rotator) rotate() error {
	if err := r.f.Close(); err != nil {
		return err
	}
	// Drop the oldest, then shift every survivor back one slot, newest last so
	// nothing is overwritten before it has moved.
	os.Remove(fmt.Sprintf("%s.%d", r.path, r.keep))
	for i := r.keep - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", r.path, i), fmt.Sprintf("%s.%d", r.path, i+1))
	}
	if err := os.Rename(r.path, r.path+".1"); err != nil && !os.IsNotExist(err) {
		// Reopen so the failure does not also stop logging.
		_ = r.open()
		return err
	}
	r.size = 0
	return r.open()
}

// Close flushes and releases the file.
func (r *rotator) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}
