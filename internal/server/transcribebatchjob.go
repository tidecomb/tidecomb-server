// Background batch transcription over a selection.
//
// Unlike convertjob.go's pool of parallel workers, this is strictly
// serial: a transcription saturates whatever compute backend the server
// has, so running more than one at a time makes every one of them slower
// rather than finishing sooner — the same reasoning transcribejob.go's
// single-slot tracker already rests on for a single interactive request.
// "A serial queue over a selection" is this package's whole job; the
// worker loop lives in transcribe.go, next to the interactive handler it
// coordinates with.
//
// What is new here is that a batch pass and an interactive one-off
// request are no longer mutually exclusive with each other, only with
// their own kind. internal/nice.BatchLevel deprioritizes this pass's
// ffmpeg/whisper-cli execs below the interactive default, so the two can
// run at the same time and the interactive one wins the CPU when they
// contend for it — see handleTranscribe and runTranscribeBatch for the
// two halves of that coexistence, and processing below for how a request
// against the one file the batch pass is *currently* on is still refused,
// since transcribing the same file twice at once would race on rewriting
// it.
package server

import (
	"context"
	"sync"
	"time"
)

// Batch job states, in the same vocabulary as every other job tracker.
const (
	transBatchStateRunning = "running"
	transBatchStateIdle    = "idle"
)

// transcribeBatchResult tallies one pass, in the same shape convert and
// delete already report theirs in.
type transcribeBatchResult struct {
	Requested   int         `json:"requested"`
	Transcribed int         `json:"transcribed"`
	Skipped     []batchItem `json:"skipped"`
	Failed      []batchItem `json:"failed"`
}

// transcribeBatchJob is the current or most recent batch pass, as the API
// reports it. Copied out under the tracker's lock before being
// marshalled, so a handler never serializes a struct the worker is
// writing.
type transcribeBatchJob struct {
	State      string `json:"state"`
	Done       int    `json:"done"`
	Total      int    `json:"total"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at,omitempty"`
	// CurrentFile is the id of the file being transcribed right now, so
	// handleTranscribe can refuse an interactive request against that
	// same file instead of racing it. Empty between files and once the
	// pass has finished.
	CurrentFile string                 `json:"current_file,omitempty"`
	Result      *transcribeBatchResult `json:"result,omitempty"`
	Error       string                 `json:"error,omitempty"` // a structural failure, not a per-file one
	// Libraries are the ids this pass may rewrite files in — the same
	// interlock convertJob.Libraries protects, asked here for the same
	// reason (see libraries.go).
	Libraries []string `json:"libraries,omitempty"`

	cancel context.CancelFunc // unexported: never marshalled
	by     jobActor           // who started it, for job history
	// cancelled records that cancel() stopped this pass — the worker turns
	// a cancel into skipped files and finishes without an error, so this
	// is the only way the history row can say "cancelled".
	cancelled bool
}

// transcribeBatch tracks the one batch pass allowed at a time — like
// converter, server-wide rather than per-library: several passes at once
// would not finish sooner, only compete with each other and with whatever
// interactive request is also using nice.BatchLevel's headroom.
type transcribeBatch struct {
	mu     sync.Mutex
	job    *transcribeBatchJob
	onDone historyHook // jobhistory.go
}

func newTranscribeBatch() *transcribeBatch { return &transcribeBatch{} }

// begin registers a running pass unless one is already running. The
// returned context is derived from parent so cancel (below) can stop the
// worker; ok reports whether the slot was claimed.
func (b *transcribeBatch) begin(parent context.Context, total int, libs []string, by jobActor) (ctx context.Context, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil && b.job.State == transBatchStateRunning {
		return nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	b.job = &transcribeBatchJob{
		State: transBatchStateRunning, Total: total, Libraries: libs,
		StartedAt: time.Now().Unix(), cancel: cancel, by: by,
	}
	return ctx, true
}

// progress records how many files are done and which one, if any, is
// running right now.
func (b *transcribeBatch) progress(done int, currentFile string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil {
		b.job.Done = done
		b.job.CurrentFile = currentFile
	}
}

// finish marks the pass done, recording its tally (and, for a failure
// that stopped the whole pass rather than one file, its error), and hands
// the outcome to job history once the lock is released.
func (b *transcribeBatch) finish(res *transcribeBatchResult, err error) {
	b.mu.Lock()
	if b.job == nil {
		b.mu.Unlock()
		return
	}
	j := b.job
	j.State = transBatchStateIdle
	j.FinishedAt = time.Now().Unix()
	j.CurrentFile = ""
	j.Result = res
	if err != nil {
		j.Error = err.Error()
	}
	var failed int64
	if res != nil {
		failed = int64(len(res.Failed))
	}
	state, msg := jobOutcome(err, j.cancelled)
	var summary any
	if res != nil {
		summary = res
	}
	h := historyFrom(j.view(), j.by, state, msg, j.FinishedAt, failed, summary)
	hook := b.onDone
	b.mu.Unlock()
	hook.record(h)
}

// status returns a copy of the current or last pass.
func (b *transcribeBatch) status() (transcribeBatchJob, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job == nil {
		return transcribeBatchJob{}, false
	}
	j := *b.job
	j.cancel = nil
	return j, true
}

// running reports whether a batch pass is in flight.
func (b *transcribeBatch) running() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.job != nil && b.job.State == transBatchStateRunning
}

// runningFor reports whether a batch pass is in flight that may rewrite
// files in this library — the same question converter.runningFor answers
// for a conversion pass, asked here so a scan can refuse for the same
// reason (see libraries.go).
func (b *transcribeBatch) runningFor(library string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job == nil || b.job.State != transBatchStateRunning {
		return false
	}
	for _, l := range b.job.Libraries {
		if l == library {
			return true
		}
	}
	return false
}

// processing reports whether the batch pass is, right now, transcribing
// this exact file — what handleTranscribe checks before letting an
// interactive request touch the same file at the same time it is the
// current item in a pass.
func (b *transcribeBatch) processing(fileID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.job != nil && b.job.State == transBatchStateRunning && b.job.CurrentFile == fileID
}

// cancel stops an in-flight pass, reporting whether there was one. Every
// file already transcribed stays transcribed — internal/subwrite only
// renames into place after ffmpeg and whisper-cli have both succeeded —
// so cancelling never loses work, it only stops starting more of it. The
// worker loop (runTranscribeBatch) is what turns the resulting ctx.Err()
// into skipped entries for whatever was left.
func (b *transcribeBatch) cancel() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job == nil || b.job.State != transBatchStateRunning {
		return false
	}
	b.job.cancelled = true
	b.job.cancel()
	return true
}

// snapshot copies the running batch pass, if any, into the shared
// job-queue shape (jobs.go).
func (b *transcribeBatch) snapshot() []jobView {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job == nil || b.job.State != transBatchStateRunning {
		return nil
	}
	return []jobView{b.job.view()}
}

// view is this pass in the shared job-queue shape — snapshot's copy while
// it runs, and the base of its history row once it finishes.
func (j *transcribeBatchJob) view() jobView {
	return jobView{
		ID:          "transcribebatch:global",
		Kind:        "transcribebatch",
		Title:       "Batch transcription",
		State:       j.State,
		Libraries:   j.Libraries,
		Done:        int64(j.Done),
		Total:       int64(j.Total),
		Percent:     percentOf(int64(j.Done), int64(j.Total)),
		CurrentFile: j.CurrentFile,
		StartedAt:   j.StartedAt,
		Cancellable: true,
	}
}
