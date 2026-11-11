// Background similar-media runs (TC-0156,
// stage 2) — the eighth job registry, modelled on transcribebatchjob.go.
//
// One run server-wide at a time, whatever the kind: czkawka saturates every
// core, so two kinds at once would only fight each other. The run is
// indeterminate — czkawka's progress bar disables itself on a pipe — so the
// job reports Phase "scanning" and no percent, the way encode's vidqc phase
// does.
//
// A run writes the report (similarreport) only on success. A failed or
// cancelled run leaves the previous report on screen and usable, which is
// the whole reason the report is replaced rather than edited.
package server

import (
	"context"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/similar"
)

const (
	similarStateRunning = "running"
	similarStateIdle    = "idle"
)

// similarSummary is a run's job-history summary. It names no paths — the
// report is the run's output, not a job log — so there is no
// job_history_log row for a similar run.
type similarSummary struct {
	Kind string `json:"kind"`
	// Groups and Files are what the saved report holds.
	Groups int `json:"groups"`
	Files  int `json:"files"`
	// DroppedUnindexed counts matched files the index did not know;
	// DroppedGroups the groups that fell below two members because of it.
	DroppedUnindexed int `json:"dropped_unindexed,omitempty"`
	DroppedGroups    int `json:"dropped_groups,omitempty"`
	// SkippedOffline are the ids of libraries left out because their base
	// path was not mounted.
	SkippedOffline []string `json:"skipped_offline,omitempty"`
	// ReportAt is the saved report's created_at, linking this row to it.
	ReportAt *time.Time `json:"report_at,omitempty"`
	// ScanSeconds is how long the similarity helper itself took.
	ScanSeconds float64 `json:"scan_seconds,omitempty"`
}

// similarJob is the current or most recent run.
type similarJob struct {
	Kind       string `json:"kind"`
	State      string `json:"state"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at,omitempty"`
	Error      string `json:"error,omitempty"`

	cancel    context.CancelFunc
	by        jobActor
	cancelled bool
}

// similarRunFunc is similar.Run's shape, swapped out by tests so no handler
// test needs the binary.
type similarRunFunc func(ctx context.Context, o similar.Options, cacheDir string) ([]similar.Group, error)

// similarRuns tracks the one run allowed at a time.
type similarRuns struct {
	mu     sync.Mutex
	job    *similarJob
	onDone historyHook // jobhistory.go

	run       similarRunFunc
	available func() bool
}

func newSimilarRuns() *similarRuns {
	return &similarRuns{run: similar.Run, available: similar.Available}
}

// begin claims the slot unless a run of any kind is in flight. The returned
// context is derived from parent so cancel can stop czkawka; the view is the
// job as started, for the 202.
func (r *similarRuns) begin(parent context.Context, kind string, by jobActor) (context.Context, jobView, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.job != nil && r.job.State == similarStateRunning {
		return nil, jobView{}, false
	}
	ctx, cancel := context.WithCancel(parent)
	r.job = &similarJob{
		Kind: kind, State: similarStateRunning,
		StartedAt: time.Now().Unix(), cancel: cancel, by: by,
	}
	return ctx, r.job.view(), true
}

// finish marks the run done and hands it to job history once the lock is
// released. summary is nil for a run that saved nothing.
func (r *similarRuns) finish(summary *similarSummary, err error) {
	r.mu.Lock()
	if r.job == nil {
		r.mu.Unlock()
		return
	}
	j := r.job
	j.State = similarStateIdle
	j.FinishedAt = time.Now().Unix()
	j.cancel()
	state, msg := jobOutcome(err, j.cancelled)
	j.Error = msg
	var sum any
	if summary != nil {
		sum = summary
	}
	h := historyFrom(j.view(), j.by, state, msg, j.FinishedAt, 0, sum)
	hook := r.onDone
	r.mu.Unlock()
	hook.record(h)
}

// runningKind returns the kind in flight, or "" when nothing is running.
func (r *similarRuns) runningKind() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.job == nil || r.job.State != similarStateRunning {
		return ""
	}
	return r.job.Kind
}

// cancel stops an in-flight run, reporting whether there was one. The
// context cancel kills czkawka; the worker then finishes without saving.
func (r *similarRuns) cancel() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.job == nil || r.job.State != similarStateRunning {
		return false
	}
	r.job.cancelled = true
	r.job.cancel()
	return true
}

// snapshot copies the running run, if any, into the shared job-queue shape.
func (r *similarRuns) snapshot() []jobView {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.job == nil || r.job.State != similarStateRunning {
		return nil
	}
	return []jobView{r.job.view()}
}

// similarKindNoun is the kind as the product UI names it (Images · Videos ·
// Audio).
func similarKindNoun(kind string) string {
	switch kind {
	case similar.KindPhoto:
		return "images"
	case similar.KindVideo:
		return "videos"
	}
	return "audio"
}

// view is this run in the shared job-queue shape. It carries no library
// scope, like install: a run only reads files, covers every library holding
// the kind, and its row names no path — so any signed-in user may see that
// one is running, which is what GET /api/tools/similar's `running` tells
// them anyway. Cancelling it is admin-only (canCancelJob), matching the
// adminOnly start.
func (j *similarJob) view() jobView {
	return jobView{
		ID:          "similar:global",
		Kind:        "similar",
		Title:       "Find similar " + similarKindNoun(j.Kind),
		State:       j.State,
		Phase:       "scanning",
		StartedAt:   j.StartedAt,
		Cancellable: true,
	}
}
