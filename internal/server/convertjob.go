// Background photo-conversion jobs. Converting is the slowest bulk action
// the dashboard offers — a RAW develop is seconds per file, so a plausible
// selection of a few hundred CR2s runs for the better part of an hour. It
// therefore runs detached like a scan (scanjob.go), with the UI polling for
// progress, rather than inside a request that would have timed out long
// before it finished.
//
// State is in-memory and per-process for the same reason a scan's is: the
// durable record of what happened is the library itself (converted files on
// disk, originals in the trash), not this. An interrupted convert leaves
// every file it had already finished intact — each one is committed
// individually — and simply stops.
package server

import (
	"context"
	"sync"
	"time"
)

// Convert job states, as reported to the client. Same vocabulary as a
// scan's, so the dashboard's polling shape is the one it already knows.
const (
	convStateRunning = "running"
	convStateIdle    = "idle"
)

// convertJob is the current or most recent conversion pass as observed by
// the API. It is copied out under the lock before being serialized, so
// handlers never marshal a struct the worker is writing.
type convertJob struct {
	Format     string         `json:"format"`
	Quality    int            `json:"quality"`
	Backend    string         `json:"backend"` // the tool doing the work
	State      string         `json:"state"`
	Done       int            `json:"done"`
	Total      int            `json:"total"`
	StartedAt  int64          `json:"started_at"`
	FinishedAt int64          `json:"finished_at,omitempty"`
	Result     *convertResult `json:"result,omitempty"` // set once it finishes
	Error      string         `json:"error,omitempty"`  // set only on a structural failure
	// Libraries are the ids the pass is rewriting files in, so a scan of
	// an unrelated library is not held up by it.
	Libraries []string           `json:"libraries,omitempty"`
	cancel    context.CancelFunc // unexported: never marshalled

	by jobActor // who started it, for job history
	// cancelled records that cancel() stopped this pass. The worker turns
	// a cancel into skipped files and finishes without an error, so this
	// flag is the only way the history row can say "cancelled".
	cancelled bool
}

// convertSummary is a conversion pass's job-history summary.
type convertSummary struct {
	Format  string         `json:"format"`
	Quality int            `json:"quality"`
	Backend string         `json:"backend"`
	Result  *convertResult `json:"result,omitempty"`
}

// converter tracks the one conversion pass allowed at a time.
//
// Deliberately server-wide rather than per-library, unlike the scanner.
// Conversion is CPU- and disk-bound in a way a scan is not: several
// passes at once on one machine finish no sooner, compete for the same
// cores, and make progress reporting meaningless. It is the same judgment
// the scheduler makes when it runs its jobs sequentially.
type converter struct {
	mu     sync.Mutex
	job    *convertJob
	onDone historyHook // jobhistory.go
}

func newConverter() *converter { return &converter{} }

// begin registers a running job unless one is already running. The
// returned context is derived from parent so cancel (below) can stop the
// worker — the same shape encodeApplyBatch.begin uses; ok reports whether
// the slot was claimed.
func (c *converter) begin(parent context.Context, format string, quality, total int, backend string, libs []string, by jobActor) (ctx context.Context, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.job != nil && c.job.State == convStateRunning {
		return nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	c.job = &convertJob{
		Format: format, Quality: quality, Backend: backend, Libraries: libs,
		State: convStateRunning, Total: total, StartedAt: time.Now().Unix(),
		cancel: cancel, by: by,
	}
	return ctx, true
}

// progress records how many files of the pass are done.
func (c *converter) progress(done int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.job != nil {
		c.job.Done = done
	}
}

// finish marks the job done, recording its tally (and, for a failure that
// stopped the whole pass rather than one file, its error), and hands the
// outcome to job history once the lock is released.
func (c *converter) finish(res *convertResult, err error) {
	c.mu.Lock()
	if c.job == nil {
		c.mu.Unlock()
		return
	}
	j := c.job
	j.State = convStateIdle
	j.FinishedAt = time.Now().Unix()
	j.Result = res
	if err != nil {
		j.Error = err.Error()
	}
	var failed int64
	if res != nil {
		failed = int64(len(res.Failed))
	}
	state, msg := jobOutcome(err, j.cancelled)
	h := historyFrom(j.view(), j.by, state, msg, j.FinishedAt, failed,
		convertSummary{Format: j.Format, Quality: j.Quality, Backend: j.Backend, Result: res})
	hook := c.onDone
	c.mu.Unlock()
	hook.record(h)
}

// status returns a copy of the current or last job.
func (c *converter) status() (convertJob, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.job == nil {
		return convertJob{}, false
	}
	return *c.job, true
}

// running reports whether a conversion is in flight.
func (c *converter) running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.job != nil && c.job.State == convStateRunning
}

// runningFor reports whether a conversion is in flight that is rewriting
// files in this library. It is what keeps a scan out of a library mid-pass:
// the walk would index a converted file as new *before* the pass moves the
// old record onto it, so the record — and with it every collection
// membership keyed by its id — would be purged.
func (c *converter) runningFor(library string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.job == nil || c.job.State != convStateRunning {
		return false
	}
	for _, l := range c.job.Libraries {
		if l == library {
			return true
		}
	}
	return false
}

// cancel stops an in-flight conversion pass, reporting whether there was
// one — finding 8: converter used to be the one registry with no cancel;
// stage 6 adds it, the same shape encodeApplyBatch.cancel uses. Every file
// already converted stays converted — each one is committed individually
// (this file's own header) — so cancelling never loses work, it only stops
// starting more of it.
func (c *converter) cancel() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.job == nil || c.job.State != convStateRunning {
		return false
	}
	c.job.cancelled = true
	c.job.cancel()
	return true
}

// snapshot copies the running conversion pass, if any, into the shared
// job-queue shape (jobs.go).
func (c *converter) snapshot() []jobView {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.job == nil || c.job.State != convStateRunning {
		return nil
	}
	return []jobView{c.job.view()}
}

// view is this pass in the shared job-queue shape — snapshot's copy while
// it runs, and the base of its history row once it finishes.
func (j *convertJob) view() jobView {
	return jobView{
		ID:          "convert:global",
		Kind:        "convert",
		Title:       "Photo conversion",
		State:       j.State,
		Libraries:   j.Libraries,
		Done:        int64(j.Done),
		Total:       int64(j.Total),
		Percent:     percentOf(int64(j.Done), int64(j.Total)),
		StartedAt:   j.StartedAt,
		Cancellable: true,
	}
}
