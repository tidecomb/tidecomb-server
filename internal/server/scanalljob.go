// Scan all: one job that scans a list of libraries one after another — the
// ninth job registry, modelled on similarjob.go (one slot server-wide, a
// cancel, a history row).
//
// It exists for load, not convenience. Clicking Scan on every row starts
// every scan at once, and several libraries walking and probing together on
// one disk is indistinguishable from a fault (the scheduler's header says
// the same about its own pass). So the run is strictly sequential, and it
// goes further than the scheduler: before each library it waits while any
// other scan is running — manual or scheduled — and the scheduler in turn
// skips its scans while a scan-all runs (maintenance.runScan), so the two
// sweeps never interleave.
//
// Each library is scanned by an ordinary (*Server).run, inline, under the
// same per-library lock and conflict guards (scanBlocker) a single Scan
// takes, so it writes the same events and the same scan:<lib> history row.
// The scan-all row adds one summary over the whole run.
//
// The library list is a cursor inside one running job, not pending state:
// nothing is queued anywhere the server would have to drain or recover, and
// a restart forgets the run like every other live job.
//
// Stop means "after this library". A single scan has no cancel (scanjob.go),
// so the in-flight one always finishes; the libraries not yet reached are
// reported as skipped. Shutdown still interrupts it through s.ctx.
package server

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// Per-library outcomes of a scan-all.
const (
	scanAllCompleted = "completed"
	scanAllFailed    = "failed"
	scanAllSkipped   = "skipped"
)

// Phases of a running scan-all: waiting for another scan to finish before
// starting the next library, or scanning one. Not "scanning": clients read
// that phase as a similar run's indeterminate progress (jobs.go jobView),
// and a scan-all has a real done/total — libraries finished of the list.
const (
	scanAllWaiting  = "waiting"
	scanAllScanning = "scanning_library"
)

// scanAllOutcome is what happened to one library in the run.
type scanAllOutcome struct {
	Library string      `json:"library"`
	State   string      `json:"state"`            // completed | failed | skipped
	Reason  string      `json:"reason,omitempty"` // why it was skipped
	Error   string      `json:"error,omitempty"`  // why it failed
	Result  *scanResult `json:"result,omitempty"` // set when completed
}

// scanAllJob is the current or most recent run, as GET /api/libraries/scan
// reports it. Outcomes grows as the run advances; a library not yet reached
// has none.
type scanAllJob struct {
	State      string           `json:"state"` // running | idle
	Mode       string           `json:"mode"`
	Libraries  []string         `json:"libraries"`
	Current    string           `json:"current,omitempty"`
	Phase      string           `json:"phase,omitempty"`
	Outcomes   []scanAllOutcome `json:"outcomes"`
	StartedAt  int64            `json:"started_at,omitempty"`
	FinishedAt int64            `json:"finished_at,omitempty"`
	Cancelled  bool             `json:"cancelled,omitempty"`
	Error      string           `json:"error,omitempty"`
	// Scan is the current library's own live status (its phase and
	// done/total), filled in by the status handler, so a client can show
	// one progress line without a second poll.
	Scan *scanJob `json:"scan,omitempty"`

	stop chan struct{} // closed by cancel
	by   jobActor
}

// scanAllSummary is a run's job-history summary.
type scanAllSummary struct {
	Mode      string           `json:"mode"`
	Libraries []scanAllOutcome `json:"libraries"`
}

// scanAllRuns tracks the one scan-all allowed at a time.
type scanAllRuns struct {
	mu     sync.Mutex
	job    *scanAllJob
	onDone historyHook // jobhistory.go
	// poll is how often a run waiting for another scan looks again;
	// shortened by tests.
	poll time.Duration
}

func newScanAllRuns() *scanAllRuns { return &scanAllRuns{poll: 2 * time.Second} }

// begin claims the slot unless a run is in flight, returning the job as
// started (for the 202).
func (r *scanAllRuns) begin(mode scan.SelectMode, libs []string, by jobActor) (scanAllJob, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.job != nil && r.job.State == scanStateRunning {
		return r.job.copy(), false
	}
	r.job = &scanAllJob{
		State: scanStateRunning, Mode: mode.String(), Libraries: libs,
		Outcomes: []scanAllOutcome{}, StartedAt: time.Now().Unix(),
		stop: make(chan struct{}), by: by,
	}
	return r.job.copy(), true
}

// copy is the job with its slices detached, safe to hand out of the lock.
func (j *scanAllJob) copy() scanAllJob {
	c := *j
	c.Libraries = append([]string(nil), j.Libraries...)
	c.Outcomes = append([]scanAllOutcome{}, j.Outcomes...)
	return c
}

// status returns a copy of the current or last run.
func (r *scanAllRuns) status() (scanAllJob, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.job == nil {
		return scanAllJob{}, false
	}
	return r.job.copy(), true
}

// running reports whether a run is in flight. The scheduler defers its own
// scans to one.
func (r *scanAllRuns) running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.job != nil && r.job.State == scanStateRunning
}

// cancel asks the in-flight run to stop after its current library,
// reporting whether there was one. It does not touch the scan in progress.
func (r *scanAllRuns) cancel() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.job == nil || r.job.State != scanStateRunning {
		return false
	}
	if !r.job.Cancelled {
		r.job.Cancelled = true
		close(r.job.stop)
	}
	return true
}

// stopped is the channel cancel closes, for the worker's waits.
func (r *scanAllRuns) stopped() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.job.stop
}

func (r *scanAllRuns) isCancelled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.job.Cancelled
}

// at records which library the run is on and what it is doing.
func (r *scanAllRuns) at(lib, phase string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.job.Current, r.job.Phase = lib, phase
}

// record appends one library's outcome.
func (r *scanAllRuns) record(o scanAllOutcome) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.job.Outcomes = append(r.job.Outcomes, o)
}

// finish marks the run done and hands it to job history once the lock is
// released. A run with any failed library ends failed, naming how many; a
// skipped library is not a failure.
func (r *scanAllRuns) finish() {
	r.mu.Lock()
	j := r.job
	j.State, j.Phase, j.Current = scanStateIdle, "", ""
	j.FinishedAt = time.Now().Unix()
	var failed int64
	for _, o := range j.Outcomes {
		if o.State == scanAllFailed {
			failed++
		}
	}
	var err error
	if failed > 0 {
		err = fmt.Errorf("%d of %d libraries failed", failed, len(j.Libraries))
		j.Error = err.Error()
	}
	state, msg := jobOutcome(err, j.Cancelled)
	h := historyFrom(j.view(), j.by, state, msg, j.FinishedAt, failed,
		scanAllSummary{Mode: j.Mode, Libraries: append([]scanAllOutcome{}, j.Outcomes...)})
	hook := r.onDone
	r.mu.Unlock()
	hook.record(h)
}

// snapshot copies the running run, if any, into the shared job-queue shape.
func (r *scanAllRuns) snapshot() []jobView {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.job == nil || r.job.State != scanStateRunning {
		return nil
	}
	return []jobView{r.job.view()}
}

// view is this run in the shared job-queue shape. Libraries carries every
// library in the run, so canSeeJob and canCancelJob apply their ordinary
// per-library rules: only a caller who can read (cancel: write) all of them
// sees (cancels) it. Done/Total count libraries, not files — the current
// library's own scan:<lib> row carries the file progress.
func (j *scanAllJob) view() jobView {
	n := len(j.Libraries)
	done := int64(len(j.Outcomes))
	return jobView{
		ID:          "scanall:global",
		Kind:        "scanall",
		Title:       "Scan " + strconv.Itoa(n) + " libraries",
		State:       j.State,
		Libraries:   append([]string(nil), j.Libraries...),
		Done:        done,
		Total:       int64(n),
		Percent:     percentOf(done, int64(n)),
		Phase:       j.Phase,
		StartedAt:   j.StartedAt,
		FinishedAt:  j.FinishedAt,
		Cancellable: true,
	}
}

// runScanAll is the worker: each library in order, one at a time. ctx is
// the server-lifetime context (the request's would die with the tab).
func (s *Server) runScanAll(ctx context.Context, mode scan.SelectMode, libs []string, by jobActor) {
	r := s.scanAll
	defer r.finish()
	stop := r.stopped()
	for i, id := range libs {
		// Wait out any other scan — a manual one, a scheduled one — so this
		// run never adds a second walk to the disk. Our own previous library
		// has already finished by now, so it does not count.
		r.at(id, scanAllWaiting)
		if ctx.Err() != nil || r.isCancelled() || !s.waitForScans(ctx, stop, r.poll) {
			for _, rest := range libs[i:] {
				r.record(scanAllOutcome{Library: rest, State: scanAllSkipped, Reason: "stopped"})
			}
			return
		}
		r.at(id, scanAllScanning)
		r.record(s.scanOneForAll(ctx, id, mode, by))
	}
}

// waitForScans blocks while any library scan is running, returning false
// if the run was stopped (or the server is shutting down) meanwhile.
func (s *Server) waitForScans(ctx context.Context, stop <-chan struct{}, poll time.Duration) bool {
	for s.scans.anyRunning() {
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-stop:
			t.Stop()
			return false
		case <-t.C:
		}
	}
	return true
}

// scanOneForAll scans one library of the run, or says why it could not.
// The checks are handleLibraryScan's, in the same order, re-made at the
// moment the run reaches the library: a library can be deleted, unplugged
// or busy by the time its turn comes, and that is a skip, not a failure.
func (s *Server) scanOneForAll(ctx context.Context, id string, mode scan.SelectMode, by jobActor) scanAllOutcome {
	out := scanAllOutcome{Library: id, State: scanAllSkipped}
	lib, err := s.library(ctx, id)
	if err != nil {
		out.Reason = "library no longer exists"
		return out
	}
	if !mounted(lib.Path) {
		out.Reason = "offline"
		return out
	}
	if msg := s.scanBlocker(id); msg != "" {
		out.Reason = msg
		return out
	}
	if _, started := s.scans.begin(id, mode, by); !started {
		out.Reason = "a scan was already queued or running for this library"
		return out
	}
	// Inline, like the scheduler: blocking here is what serializes the run.
	if err := s.run(ctx, *lib, mode); err != nil {
		// The drive went away between the mount check and the walk: the
		// offline case arriving late, as maintenance.runScan treats it.
		if errors.Is(err, scan.ErrNotMounted) {
			out.Reason = "offline"
			return out
		}
		out.State, out.Error = scanAllFailed, err.Error()
		return out
	}
	out.State = scanAllCompleted
	if j, ok := s.scans.status(id); ok {
		out.Result = j.Result
	}
	return out
}
