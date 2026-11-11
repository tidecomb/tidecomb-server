// Background video cut / smart cut jobs
// (TC-0132, stage
// 7, finding 6). handleCut (videocut.go) used to run the whole remux inline
// under r.Context(): invisible to any job view, uncancellable, and outside
// the --transcode-sessions budget even though a smart cut genuinely
// re-encodes its head/tail segments — the one encode in the app that could
// oversubscribe the machine. It also died outright if the caller navigated
// away or closed the tab, the exact bug scanjob.go's own header was written
// to fix.
//
// This is the seventh instance of the scanjob.go pattern, keyed per file
// like transcriber (transcribejob.go) rather than server-wide like converter
// (convertjob.go): a lossless cut is fast, and a smart cut's own re-encode
// is already bounded by the shared --transcode-sessions budget
// (acquireEncodeSlot, encodeapply.go), so there is no reason a cut of one
// file should block a cut of a different one the way transcription's own
// CPU-saturation argument blocks a second transcript. Different files may
// cut concurrently, the same posture installer.begin already takes for
// different components.
//
// State is in-memory and per-process. A restart forgets any job, which is
// safe because the durable record of a cut is the file on disk:
// scan.CutFile/CutFileSmart's commit step (internal/scan/videocut.go) only
// retires the original and renames the trimmed result into place after the
// remux has already fully succeeded — a job interrupted by a restart either
// never committed (original untouched) or already fully committed.
package server

import (
	"context"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/smartcut"
)

// Cut job states, matching every other registry's vocabulary.
const (
	cutStateRunning = "running"
	cutStateIdle    = "idle"
)

// cutResult is the wire shape of a finished cut's outcome — a JSON-tagged
// copy of scan.CutOutcome, which carries no tags of its own since nothing
// serialized it directly before this (the old synchronous handleCut instead
// re-fetched the refreshed record via search.Run and returned that). NewID/
// NewPath are set only for a "Save as new" cut; a client resolves whichever
// of ID/NewID actually names the record it should now show via the
// ordinary GET /api/files/{id}.
type cutResult struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	NewID   string `json:"new_id,omitempty"`
	NewPath string `json:"new_path,omitempty"`
	// Notes names the tracks a smart cut dropped (scan.CutOutcome.Notes).
	Notes string `json:"notes,omitempty"`
}

// cutJob is one file's cut as the API reports it. Copied out under the
// cutter's lock before being marshalled, so a handler never serializes a
// struct the worker is writing.
type cutJob struct {
	File    string `json:"file"`
	Library string `json:"library"`
	State   string `json:"state"`
	// Smart names which of the two save verbs this job is running, so the
	// job-queue title (snapshot, below) can say "Smart cut" rather than a
	// generic "Video cut" for the one that re-encodes.
	Smart bool `json:"smart"`
	// Percent is live ffmpeg progress, fed by smartcut.WriteOptions.OnProgress
	// (via progress below) — set only for a smart cut whose plan needs a
	// re-encode, and only once ffmpeg has reported real progress against a
	// known duration (job-queue item stage 7, mirroring the same
	// percentOf/OnProgress convention encodeApplyBatch.fileProgress
	// established in stage 5). Omitted (0) for a plain lossless cut, which
	// has nothing to report — matching remux.Spec.Duration's "0 means
	// unknown" convention.
	Percent    int        `json:"percent,omitempty"`
	StartedAt  int64      `json:"started_at"`
	FinishedAt int64      `json:"finished_at,omitempty"`
	Result     *cutResult `json:"result,omitempty"`
	Error      string     `json:"error,omitempty"`

	cancel context.CancelFunc // unexported: never marshalled
	// log is the ffmpeg output ring buffer, fed live by
	// smartcut.WriteOptions.OnOutput (via appendLog below) — the job
	// detail page's log (job-queue item stage 5's jobLog, reused here
	// rather than a second ring-buffer type). Unexported: never marshalled,
	// same as cancel. Always allocated, even for a plain cut, which simply
	// never has anything appended to it — the same "no output captured
	// yet" honest placeholder every other kind with nothing wired shows.
	log *jobLog
	by  jobActor // who started it, for job history
}

// cutSummary is a cut's job-history summary. File is the record id the
// cut was started on, so a client can link to it.
type cutSummary struct {
	File   string     `json:"file"`
	Smart  bool       `json:"smart"`
	Result *cutResult `json:"result,omitempty"`
	// Plan is a smart cut's plan — what was copied losslessly and what
	// re-encoded, or why it was refused — kept because the live log that
	// showed it is otherwise gone once the job finishes.
	Plan *cutPlanSummary `json:"plan,omitempty"`
}

// cutPlanSummary is smartcut.Plan as job history records it. Times are
// seconds in the source.
type cutPlanSummary struct {
	Start       float64 `json:"start"`
	End         float64 `json:"end"`
	WholeEncode bool    `json:"whole_encode"`
	HeadEncode  bool    `json:"head_encode"`
	TailEncode  bool    `json:"tail_encode"`
	MiddleStart float64 `json:"middle_start,omitempty"`
	MiddleEnd   float64 `json:"middle_end,omitempty"`
	Description string  `json:"description"`
}

func cutPlanSummaryOf(p *smartcut.Plan) *cutPlanSummary {
	if p == nil {
		return nil
	}
	return &cutPlanSummary{
		Start: p.Range.Start, End: p.Range.End,
		WholeEncode: p.WholeEncode, HeadEncode: p.HeadEncode, TailEncode: p.TailEncode,
		MiddleStart: p.MiddleStart, MiddleEnd: p.MiddleEnd,
		Description: p.Describe(),
	}
}

// savedLog is the job's output as job history keeps it, or nil when it
// printed nothing (a plain cut shells out without a log).
func (j *cutJob) savedLog() *string {
	if j.log == nil {
		return nil
	}
	out := j.log.saved(maxSavedJobLogBytes)
	if out == "" {
		return nil
	}
	return &out
}

// cutter tracks video cut / smart cut jobs, keyed by file id — one cut per
// file at a time; different files may cut concurrently. See this file's own
// header for why that differs from transcriber's single global slot.
type cutter struct {
	mu     sync.Mutex
	jobs   map[string]*cutJob
	onDone historyHook // jobhistory.go
}

func newCutter() *cutter { return &cutter{jobs: map[string]*cutJob{}} }

// begin claims the slot for fileID. ok is false only when this exact file
// already has one running — unlike transcriber.begin, a different file's
// job in flight is never a reason to refuse.
//
// The returned *cutJob is the identity token for finish: it goes to the
// worker goroutine and nowhere else, so a cancelled-and-replaced job cannot
// have its successor's state overwritten by the loser's late finish.
// Handlers read state through status, which copies.
func (m *cutter) begin(parent context.Context, fileID, library string, smart bool, by jobActor) (*cutJob, context.Context, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[fileID]; ok && j.State == cutStateRunning {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	j := &cutJob{
		File: fileID, Library: library, State: cutStateRunning, Smart: smart,
		StartedAt: time.Now().Unix(), cancel: cancel, log: newJobLog(), by: by,
	}
	m.jobs[fileID] = j
	return j, ctx, true
}

// status returns a copy of a file's current or last cut job.
func (m *cutter) status(fileID string) (cutJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[fileID]
	if !ok {
		return cutJob{}, false
	}
	return *j, true
}

// appendLog feeds one line of live ffmpeg output into j's log —
// smartcut.WriteOptions.OnOutput's destination, wired at handleCut's
// smart-cut call site (videocut.go). A no-op once j has been displaced
// (cancelled and forgotten, or replaced by a later cut of the same file),
// the same guard progress below and transcriber.progress use for the
// identical reason — checked under the cutter's own lock and then released
// before appending, since jobLog owns its own lock and appending is what a
// busy ffmpeg process calls often (mirrors encodeApplyBatch.appendLog).
func (m *cutter) appendLog(j *cutJob, line string) {
	m.mu.Lock()
	current := m.jobs[j.File] == j
	m.mu.Unlock()
	if current {
		j.log.append(line)
	}
}

// progress records how far into a smart cut's re-encode ffmpeg has
// reported getting — smartcut.WriteOptions.OnProgress's destination, wired
// only for a smart cut (a plain -c copy cut has nothing to report).
// duration <= 0 means unknown (remux.Spec.Duration's own convention) and
// is left unreported rather than guessed at. A no-op once j has been
// displaced, matching appendLog and transcriber.progress.
func (m *cutter) progress(j *cutJob, sec, duration float64) {
	if duration <= 0 {
		return
	}
	pct := int(sec / duration * 100)
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.jobs[j.File] == j {
		j.Percent = pct
	}
}

// logTail returns up to n of the most recent lines from fileID's current
// (or last) cut's log — empty when there has never been one, or the file
// was never cut. Used by jobs.go's GET /api/jobs/{id}/log.
func (m *cutter) logTail(fileID string, n int) string {
	m.mu.Lock()
	j, ok := m.jobs[fileID]
	m.mu.Unlock()
	if !ok || j.log == nil {
		return ""
	}
	return j.log.tail(n)
}

// runningIn reports whether a cut is in flight in a library — the reverse
// half of handleCut's own scan/convert checks (videocut.go), asked by
// handleLibraryScan (libraries.go) so a walk cannot start mid-cut and
// purge-then-re-add the record the commit step is about to place, losing
// its id. The same hazard every other write registry is already checked
// for there; a cut becoming detached in this stage is what makes the
// window worth guarding — synchronous under a request, it was at most one
// HTTP round trip long.
func (m *cutter) runningIn(library string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.State == cutStateRunning && j.Library == library {
			return true
		}
	}
	return false
}

// finish records the outcome. A no-op once the job has been displaced
// (cancelled and forgotten, or replaced by a later cut of the same file),
// matching transcriber.finish's identical guard.
//
// The outcome goes to job history once the lock is released — the log
// does not (job-history decisions, 2026-09-23: summary only).
func (m *cutter) finish(j *cutJob, out scan.CutOutcome, err error) {
	m.mu.Lock()
	if m.jobs[j.File] != j {
		m.mu.Unlock()
		return // cancelled and forgotten (cancel recorded it), or already replaced
	}
	j.State = cutStateIdle
	j.FinishedAt = time.Now().Unix()
	if err != nil {
		j.Error = err.Error()
	} else {
		j.Result = &cutResult{ID: out.ID, Path: out.Path, NewID: out.NewID, NewPath: out.NewPath, Notes: out.Notes}
	}
	state, msg := jobOutcome(err, false)
	h := historyFrom(j.view(), j.by, state, msg, j.FinishedAt, 0,
		cutSummary{File: j.File, Smart: j.Smart, Result: j.Result, Plan: cutPlanSummaryOf(out.Plan)})
	// Saved like encode's: a smart cut's log is its stream list and the
	// plan it actually ran, and a finished job has no live log left.
	h.Log = j.savedLog()
	hook := m.onDone
	m.mu.Unlock()
	hook.record(h)
}

// cancel stops an in-flight cut and forgets it, reporting whether there was
// one — forgotten rather than marked failed, matching transcriber.cancel's
// own reasoning: the person who clicked Cancel knows why it stopped, and
// leaving "context canceled" on the page would read as a fault rather than
// their own deliberate act.
//
// The original file is untouched either way: scan.CutFile/CutFileSmart only
// retire the original and rename the trimmed result into place
// (commitCutResult) after the remux itself has already fully succeeded, so
// a cancel landing before that point can never publish a half-written file
// — and one landing after it is simply too late to stop, the same race
// every cancellable job's own commit step already has.
//
// Job history still gets a cancelled row — written here, since finish is a
// no-op once the entry is gone.
func (m *cutter) cancel(fileID string) bool {
	m.mu.Lock()
	j, ok := m.jobs[fileID]
	if !ok || j.State != cutStateRunning {
		m.mu.Unlock()
		return false
	}
	delete(m.jobs, fileID)
	j.cancel()
	h := historyFrom(j.view(), j.by, db.JobStateCancelled, "", time.Now().Unix(), 0,
		cutSummary{File: j.File, Smart: j.Smart})
	h.Log = j.savedLog()
	hook := m.onDone
	m.mu.Unlock()
	hook.record(h)
	return true
}

// snapshot copies every cut currently running into the shared job-queue
// shape (jobs.go). File is itself the job's one file, so it doubles as
// CurrentFile — resolved to a path and gated on canWrite by handleJobs,
// same as transcriber's identical single-file case. Percent carries
// through whatever progress has been reported so far (0 for a plain
// lossless cut, which has nothing to report — the dashboard's Progress bar
// falls back to its indeterminate state for that case, job-queue item
// stage 4).
func (m *cutter) snapshot() []jobView {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []jobView
	for _, j := range m.jobs {
		if j.State != cutStateRunning {
			continue
		}
		out = append(out, j.view())
	}
	return out
}

// view is this cut in the shared job-queue shape — snapshot's copy while it
// runs, and the base of its history row once it stops.
func (j *cutJob) view() jobView {
	title := "Video cut"
	if j.Smart {
		title = "Smart cut"
	}
	return jobView{
		ID:          "cut:" + j.File,
		Kind:        "cut",
		Title:       title,
		State:       j.State,
		Library:     j.Library,
		Percent:     j.Percent,
		CurrentFile: j.File,
		StartedAt:   j.StartedAt,
		Cancellable: true,
	}
}
