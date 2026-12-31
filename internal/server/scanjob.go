// Background scan jobs. A dashboard-triggered scan used to run inline in
// the request handler, which meant a long scan (a full metadata rebuild
// runs for many minutes) gave the user no progress and — because it was
// bound to the request context — was cancelled outright if they navigated
// away or closed the tab. Scans now run detached, and the UI polls for
// status.
//
// State is deliberately in-memory and per-process: a restart forgets any
// job, and an interrupted scan leaves no trace beyond whatever it already
// committed. That is safe because the scan pipeline is generation-based and
// idempotent — re-running it converges — and the durable record of the last
// successful scan is the libraries row's stats, not this.
package server

import (
	"context"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// Scan job states, as reported to the client.
const (
	scanStateRunning = "running"
	scanStateIdle    = "idle"
)

// Scan phases, in the order they occur. The walk reports no progress
// counts (it discovers its own total as it goes), so it is a label only;
// the two long passes report done/total via scan.MetaOptions.OnProgress.
const (
	phaseQueued  = "queued"  // accepted, waiting for scanGate (another scan is running)
	phaseWalking = "walking" // file sync: added/updated/moved/purged
)

// scanJob is one library's scan as observed by the API. It is copied out
// under the scanner's lock before being serialized, so handlers never
// marshal a struct another goroutine is writing.
type scanJob struct {
	Library    string      `json:"library"`
	Mode       string      `json:"mode"` // "pending" | "verify" | "all"
	State      string      `json:"state"`
	Phase      string      `json:"phase,omitempty"`
	Done       int         `json:"done"`
	Total      int         `json:"total"`
	StartedAt  int64       `json:"started_at"`            // unix seconds
	FinishedAt int64       `json:"finished_at,omitempty"` // unix seconds
	Result     *scanResult `json:"result,omitempty"`      // set once it succeeds
	Error      string      `json:"error,omitempty"`       // set once it fails

	by jobActor // unexported: who started it, for job history
}

// scanHistorySummary is a scan's job-history summary: the tier it ran at, plus the
// same tally the status endpoint reports (absent when the scan failed).
type scanHistorySummary struct {
	Mode string `json:"mode"`
	*scanResult
}

// scanner tracks the current or most recent scan of each library. One scan
// per library at a time. Different libraries' scans are all registered at
// once but run one at a time through scanGate; a scan waiting there is
// already "running" (phase queued), so every guard that asks
// scans.running(id) treats its library as busy from the moment it is
// accepted.
type scanner struct {
	mu     sync.Mutex
	jobs   map[string]*scanJob
	onDone historyHook // jobhistory.go
}

func newScanner() *scanner { return &scanner{jobs: map[string]*scanJob{}} }

// begin registers a running job for library, unless one is already
// running. The returned bool reports whether it claimed the slot; a caller
// that gets false must not start work.
func (m *scanner) begin(library string, mode scan.SelectMode, by jobActor) (scanJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[library]; ok && j.State == scanStateRunning {
		return *j, false
	}
	j := &scanJob{
		Library:   library,
		Mode:      mode.String(),
		State:     scanStateRunning,
		StartedAt: time.Now().Unix(),
		by:        by,
	}
	m.jobs[library] = j
	return *j, true
}

// status returns a copy of the library's current or last job.
func (m *scanner) status(library string) (scanJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[library]
	if !ok {
		return scanJob{}, false
	}
	return *j, true
}

// running reports whether a scan is in flight for library.
func (m *scanner) running(library string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[library]
	return ok && j.State == scanStateRunning
}

// anyRunning reports whether any library is scanning. A scan-all waits on
// it before each library (scanalljob.go), so it never adds a second walk.
func (m *scanner) anyRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.State == scanStateRunning {
			return true
		}
	}
	return false
}

// snapshot copies every library scan currently running into the shared
// job-queue shape (jobs.go). A scan cannot be cancelled today, and it has
// no single "current file" — its progress is a done/total count over
// whichever phase it is in — so Cancellable stays false and CurrentFile
// unset.
func (m *scanner) snapshot() []jobView {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []jobView
	for lib, j := range m.jobs {
		if j.State != scanStateRunning {
			continue
		}
		out = append(out, j.view(lib))
	}
	return out
}

// view is this job in the shared job-queue shape — snapshot's copy of a
// running scan, and the base of its history row once it finishes.
func (j *scanJob) view(lib string) jobView {
	v := jobView{
		ID:        "scan:" + lib,
		Kind:      "scan",
		Title:     "Library scan",
		State:     j.State,
		Library:   lib,
		Done:      int64(j.Done),
		Total:     int64(j.Total),
		Percent:   percentOf(int64(j.Done), int64(j.Total)),
		StartedAt: j.StartedAt,
	}
	// Only "queued" crosses into the shared shape. The scan's other phases
	// are its own vocabulary, and jobView.Phase values carry meaning to
	// clients (similar's "scanning" is an indeterminate bar).
	if j.Phase == phaseQueued {
		v.Phase = phaseQueued
	}
	return v
}

// setPhase records which pass the job is in, resetting the counters (the
// new pass counts from zero and usually has a different total).
func (m *scanner) setPhase(library, phase string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[library]; ok {
		j.Phase, j.Done, j.Total = phase, 0, 0
	}
}

// progress is the scan.MetaOptions.OnProgress sink: called from extraction
// workers, so it takes the lock like every other mutator.
func (m *scanner) progress(library, phase string, done, total int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[library]; ok {
		j.Phase, j.Done, j.Total = phase, done, total
	}
}

// finish marks the job done, recording either its summary or its error,
// and hands the outcome to job history once the lock is released.
func (m *scanner) finish(library string, res *scanResult, err error) {
	m.mu.Lock()
	j, ok := m.jobs[library]
	if !ok {
		m.mu.Unlock()
		return
	}
	j.State, j.Phase = scanStateIdle, ""
	j.FinishedAt = time.Now().Unix()
	var failed int64
	if err != nil {
		j.Error = err.Error()
	} else {
		j.Result = res
		failed = int64(res.MetaFailed)
	}
	state, msg := jobOutcome(err, false)
	// The phase counters describe whichever pass ran last, which means
	// nothing once the scan is over; the summary carries the real tally.
	v := j.view(library)
	v.Done, v.Total = 0, 0
	h := historyFrom(v, j.by, state, msg, j.FinishedAt, failed,
		scanHistorySummary{Mode: j.Mode, scanResult: res})
	hook := m.onDone
	m.mu.Unlock()
	hook.record(h)
}

// run is one whole library scan, scanLibrary, followed by the start of the job
// that measures the loudness of its new audio files. The job is started here,
// after scanLibrary has released scanGate, and runs on its own: it decodes every
// file it measures, and must never hold up another library's scan.
func (s *Server) run(ctx context.Context, lib config.Library, mode scan.SelectMode) error {
	if err := s.scanLibrary(ctx, lib, mode); err != nil {
		return err
	}
	var by jobActor
	if j, ok := s.scans.status(lib.ID); ok {
		by = j.by
	}
	s.startLoudness(lib, by)
	return nil
}

// scanLibrary executes the full scan pipeline for lib, records the outcome for the
// status endpoint, and returns the error it recorded.
//
// The returned error is the same one stored on the job, but still *typed* —
// the job carries it as a display string, so a caller that needs to know
// which failure happened (the scheduler distinguishes scan.ErrNotMounted
// from a real fault) has to have it from here. Reconstructing that by
// re-stat'ing the path afterwards misclassifies in both directions.
//
// ctx is the caller's: the HTTP handler passes the server-lifetime context
// rather than the request's, so the scan survives a client disconnect but
// still stops at shutdown; the scheduler passes its pass context. It is a
// parameter and not s.ctx so a future per-job deadline is expressible.
//
// The HTTP handler calls this on its own goroutine; the scheduler calls it
// inline, which is what serializes background maintenance.
//
// Every scan, whoever started it, waits its turn at scanGate first, so
// library scans run one at a time server-wide (TC-0184). Each one's metadata
// phase runs scanJobs extractors, usually against the same drive, and the
// per-library Scan buttons sit side by side and invite several clicks; side
// by side the scans only contend for the disk and the database's one writer.
// The gate covers the whole scan, walk and metadata alike, because the
// metadata phase is the heavy part.
func (s *Server) scanLibrary(ctx context.Context, lib config.Library, mode scan.SelectMode) error {
	id := lib.ID
	s.scans.setPhase(id, phaseQueued)
	if err := s.scanGate.acquire(ctx); err != nil {
		// Shut down before its turn came: nothing was walked, and there is
		// nothing to report about the library itself.
		s.scans.finish(id, nil, err)
		return err
	}
	defer s.scanGate.release()

	out := &scanResult{}
	// Measured around the whole pass, walk and metadata phase alike, because
	// that is the number an operator compares against the window they gave it.
	started := time.Now()
	finish := func(err error) {
		s.metrics.ScanFinished(id, mode.String(), scanResultLabel(err),
			time.Since(started).Seconds())
	}

	rec := s.newRecorder(ctx, lib)
	defer rec.close()

	s.scans.setPhase(id, phaseWalking)
	// Hold the ingest gate for the walk only. The walk is what indexes new
	// paths and then purges everything it did not see, so it is the phase a
	// concurrent upload commit must not land inside; the metadata phase
	// below selects its files from the database and is harmless beside one.
	releaseIngest := s.ingest.exclusive(id)
	res, err := scan.Scan(ctx, s.store, lib)
	releaseIngest()
	if err != nil {
		rec.scanError(err)
		finish(err)
		s.scans.finish(id, nil, err)
		return err
	}
	out.Found, out.Added, out.Updated = res.Found, res.Added, res.Updated
	out.Moved, out.Unchanged, out.Purged = res.Moved, res.Unchanged, res.Purged
	out.TotalSize = res.TotalSize

	meta, err := scan.RefreshMetadata(ctx, s.store, lib, scan.MetaOptions{
		Mode:              mode,
		Workers:           scanJobs,
		OnFailure:         rec.failure,
		OnIntegrity:       rec.integrity,
		OnBackfillOutcome: rec.backfillFailure,
		OnProgress: func(phase string, done, total int) {
			s.scans.progress(id, phase, done, total)
		},
	})
	if err != nil {
		rec.scanError(err)
		finish(err)
		s.scans.finish(id, nil, err)
		return err
	}
	out.MetaPending = meta.Pending
	out.MetaUpdated = meta.Updated
	out.MetaFailed = meta.Failed
	out.MetaIncomplete = meta.Incomplete
	out.MetaBackfillFailed = meta.BackfillFailed
	out.MetaThumbnailEmbedFailed = meta.EmbedFailed
	rec.scanDone(mode, out)
	finish(nil)
	// What the scan did to the index. The purge count is the one to watch: a
	// half-mounted drive, a repointed path or an mv at the wrong level all
	// arrive as a purge spike, which is the general form of the class of
	// problem that motivated all of this.
	s.metrics.ScanFiles(id, "added", out.Added)
	s.metrics.ScanFiles(id, "updated", out.Updated)
	s.metrics.ScanFiles(id, "moved", out.Moved)
	s.metrics.ScanFiles(id, "purged", out.Purged)
	s.metrics.ScanFiles(id, "unchanged", out.Unchanged)
	s.metrics.ScanExtractFailures(id, out.MetaFailed)
	s.metrics.ScanIncomplete(id, out.MetaIncomplete)
	s.scans.finish(id, out, nil)
	return nil
}

// scanGate lets one library scan run at a time, server-wide, in the order
// they arrived. Strict FIFO rather than a sync.Mutex (which promises no
// order), so scans start in the order the Scan buttons were clicked.
//
// The waiters are pending work held only in memory: a restart forgets them,
// as it forgets every live job, and a library left waiting is simply not
// scanned (the scan pipeline converges on the next run).
type scanGate struct {
	mu      sync.Mutex
	busy    bool
	waiters []chan struct{}
}

// acquire blocks until it is this caller's turn, or ctx ends first.
func (g *scanGate) acquire(ctx context.Context) error {
	g.mu.Lock()
	if !g.busy {
		g.busy = true
		g.mu.Unlock()
		return nil
	}
	turn := make(chan struct{})
	g.waiters = append(g.waiters, turn)
	g.mu.Unlock()

	select {
	case <-turn:
		return nil
	case <-ctx.Done():
	}
	g.mu.Lock()
	for i, w := range g.waiters {
		if w == turn {
			g.waiters = append(g.waiters[:i], g.waiters[i+1:]...)
			g.mu.Unlock()
			return ctx.Err()
		}
	}
	g.mu.Unlock()
	// release handed us the turn as ctx ended: pass it on rather than
	// leaving the gate held by nobody.
	g.release()
	return ctx.Err()
}

// release ends the current turn, handing it to the next waiter if any.
func (g *scanGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.waiters) == 0 {
		g.busy = false
		return
	}
	next := g.waiters[0]
	g.waiters = g.waiters[1:]
	close(next)
}
