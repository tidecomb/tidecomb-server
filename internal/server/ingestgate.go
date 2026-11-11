package server

import (
	"context"
	"sync"
	"time"
)

// ingestGate serializes an upload commit against the operations that
// rewrite a library underneath it: the scan walk and a conversion pass.
//
// Only the *placement* half of a commit needs this. Everything before it
// happens inside <library>/.mm-staging, which the scan walk skips and no
// convert can see, so a 45-minute video upload is never blocked by a
// scheduled scan — which is the whole point of staging the bytes first.
//
// Two things go wrong without it, both at the moment the staged file is
// renamed into the visible tree and its row written:
//
//   - A walk that reaches the destination directory after the rename
//     indexes the file as new, then races the commit's own PutFile for the
//     same (library, path).
//   - A conversion writing its output to that same path has no reservation
//     the commit respects, nor the commit one it respects, so one of the
//     two files is silently overwritten.
//
// Scan and convert win, and the uploader waits. That precedence is not a
// tunable: a scan holds this for the length of a walk and a commit for a
// fraction of a second, so the reverse would let a busy backup postpone a
// library's scan indefinitely. A sync.RWMutex gives it for free — once a
// writer is waiting, new readers stop being admitted, so the in-flight
// commits drain and no reader starves the walk.
type ingestGate struct {
	mu   sync.Mutex
	libs map[string]*sync.RWMutex
}

func newIngestGate() *ingestGate {
	return &ingestGate{libs: map[string]*sync.RWMutex{}}
}

func (g *ingestGate) lockFor(library string) *sync.RWMutex {
	g.mu.Lock()
	defer g.mu.Unlock()
	l, ok := g.libs[library]
	if !ok {
		l = &sync.RWMutex{}
		g.libs[library] = l
	}
	return l
}

// commit claims library for the placement half of one upload commit,
// waiting up to timeout. Concurrent commits of different files are
// independent and all hold it at once; only a scan or a convert excludes
// them.
//
// It returns a release func and true on success. On timeout it returns
// false and the caller answers 409 with a Retry-After — the staged bytes
// are already safe and complete, so parking that one file and coming back
// costs the client nothing but a delay.
func (g *ingestGate) commit(ctx context.Context, library string, timeout time.Duration) (func(), bool) {
	l := g.lockFor(library)
	deadline := time.Now().Add(timeout)
	// TryRLock rather than RLock so the wait is bounded, and so a waiting
	// writer (the scan) makes this fail fast rather than queue behind a
	// walk that may run for minutes.
	for {
		if l.TryRLock() {
			return l.RUnlock, true
		}
		if time.Now().After(deadline) {
			return nil, false
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(ingestRetryInterval):
		}
	}
}

// exclusive claims library for a scan walk or a conversion pass, blocking
// until in-flight commits have finished. Callers hold it for the phase that
// actually rewrites the library, not for the whole job.
func (g *ingestGate) exclusive(library string) func() {
	l := g.lockFor(library)
	l.Lock()
	return l.Unlock
}

const (
	// ingestCommitWait bounds how long a commit waits for a scan or convert
	// to release a library.
	ingestCommitWait = 30 * time.Second
	// ingestRetryInterval paces the wait. A commit is sub-second, so the
	// common case is a single retry; the interval only matters when a walk
	// holds the gate, and then the client is going to wait out the timeout
	// regardless.
	ingestRetryInterval = 250 * time.Millisecond
)
