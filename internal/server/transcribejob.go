// Background transcription jobs. A transcript is minutes of saturated CPU
// followed by a full rewrite of the file, so it cannot run inside a request:
// the caller would hold a connection for the duration and a client that
// navigated away would cancel a job halfway through rewriting a
// multi-gigabyte file.
//
// This is the **fourth** instance of the pattern scanjob.go established —
// after scanner, converter and installer — and the second (after installer)
// to need per-job cancellation. The tracker item recorded the question of
// whether to generalise scanjob.go over a result payload or accept another
// job type; four copies in, the answer is plainly the second, and the
// duplication stays cheap and legible.
//
// State is in-memory and per-process. A restart forgets any job, which is
// safe because the durable record of a transcript is the track inside the
// file: internal/subwrite commits atomically, so a job interrupted by a
// restart either wrote nothing or wrote everything.
package server

import (
	"context"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/transcribe"
)

// Transcription job states, matching scanJob's vocabulary so the dashboard
// reads one set of words across every job in the product.
const (
	transcribeStateRunning = "running"
	transcribeStateIdle    = "idle"
)

// transcribeJob is one file's transcription as the API reports it. Copied
// out under the transcriber's lock before being marshalled, so a handler
// never serializes a struct the worker is writing.
type transcribeJob struct {
	File    string `json:"file"`
	Library string `json:"library"`
	State   string `json:"state"`
	// Percent is whisper's own progress, which is coarse: one update per
	// 30-second chunk of audio, covering the transcription only. The mux
	// that follows is a stream copy, so a client should expect 100% and
	// then a short pause.
	Percent    int   `json:"percent"`
	StartedAt  int64 `json:"started_at"`
	FinishedAt int64 `json:"finished_at,omitempty"`
	// Cues and Language describe a finished run. Written distinguishes "no
	// speech was found" (cues 0, written false, no error — not a failure)
	// from a run that changed the file.
	Cues     int    `json:"cues,omitempty"`
	Language string `json:"language,omitempty"`
	Written  bool   `json:"written,omitempty"`
	Error    string `json:"error,omitempty"`

	cancel context.CancelFunc // unexported: never marshalled
	by     jobActor           // who started it, for job history
}

// transcribeSummary is a transcription's job-history summary. File is the
// record id, so a client can link to it; the path is not stored.
type transcribeSummary struct {
	File     string `json:"file"`
	Cues     int    `json:"cues"`
	Language string `json:"language,omitempty"`
	Written  bool   `json:"written"`
}

// transcriber tracks transcription jobs, keyed by file id.
//
// ⚠️ Keyed per file but limited to **one at a time server-wide**. A
// transcription saturates the CPU — with a GPU backend it saturates that
// too — so running several concurrently makes all of them slower and makes
// the machine unusable for the browsing the library is for. Per-file keys
// exist so a client can poll the file it asked about, not to permit
// concurrency.
type transcriber struct {
	mu     sync.Mutex
	jobs   map[string]*transcribeJob
	onDone historyHook // jobhistory.go
}

func newTranscriber() *transcriber { return &transcriber{jobs: map[string]*transcribeJob{}} }

// begin claims the single slot for fileID.
//
// busy names the file already running when the slot is taken, so the caller
// can say whether it is this file or another one — two different situations
// with two different remedies (wait, versus you already asked for this).
//
// The returned *transcribeJob is the identity token for progress and
// finish: it goes to the worker and nowhere else, so a cancelled and
// replaced job cannot have its successor's state overwritten by the loser's
// late finish. Handlers read through status, which copies.
func (m *transcriber) begin(parent context.Context, fileID, library string, by jobActor) (*transcribeJob, context.Context, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, j := range m.jobs {
		if j.State == transcribeStateRunning {
			return nil, nil, id
		}
	}
	ctx, cancel := context.WithCancel(parent)
	j := &transcribeJob{
		File:      fileID,
		Library:   library,
		State:     transcribeStateRunning,
		StartedAt: time.Now().Unix(),
		cancel:    cancel,
		by:        by,
	}
	m.jobs[fileID] = j
	return j, ctx, ""
}

// status returns a copy of a file's current or last job.
func (m *transcriber) status(fileID string) (transcribeJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[fileID]
	if !ok {
		return transcribeJob{}, false
	}
	return *j, true
}

// running reports whether any transcription is in flight, and for which
// file. Used to refuse a scan of a library being transcribed into.
func (m *transcriber) running() (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, j := range m.jobs {
		if j.State == transcribeStateRunning {
			return id, true
		}
	}
	return "", false
}

// runningIn reports whether a transcription is in flight in a library.
func (m *transcriber) runningIn(library string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.State == transcribeStateRunning && j.Library == library {
			return true
		}
	}
	return false
}

// progress records whisper's percentage. A no-op once the job has been
// displaced, so a cancelled run still draining output cannot move a
// successor's bar.
func (m *transcriber) progress(j *transcribeJob, percent int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.jobs[j.File] == j {
		j.Percent = percent
	}
}

// finish records the outcome, and hands it to job history once the lock is
// released.
func (m *transcriber) finish(j *transcribeJob, res transcribe.Result, err error) {
	m.mu.Lock()
	if m.jobs[j.File] != j {
		m.mu.Unlock()
		return // cancelled and forgotten (cancel recorded it), or already replaced
	}
	j.State = transcribeStateIdle
	j.FinishedAt = time.Now().Unix()
	j.Cues, j.Language, j.Written = res.Cues, res.Language, res.Written
	if err != nil {
		j.Error = err.Error()
	} else {
		j.Percent = 100
	}
	state, msg := jobOutcome(err, false)
	h := historyFrom(j.view(), j.by, state, msg, j.FinishedAt, 0,
		transcribeSummary{File: j.File, Cues: j.Cues, Language: j.Language, Written: j.Written})
	hook := m.onDone
	m.mu.Unlock()
	hook.record(h)
}

// cancel stops an in-flight transcription and forgets it, reporting whether
// there was one.
//
// Forgotten rather than marked failed, for the same reason installer.cancel
// does it: the person who pressed Cancel knows why it stopped, and leaving
// "context canceled" on the page reads as a fault rather than as their own
// act. The file is untouched — internal/subwrite only renames into place
// after ffmpeg has succeeded, so cancelling can never publish a half-written
// file.
//
// Job history still gets a cancelled row — written here, since finish is a
// no-op once the entry is gone.
func (m *transcriber) cancel(fileID string) bool {
	m.mu.Lock()
	j, ok := m.jobs[fileID]
	if !ok || j.State != transcribeStateRunning {
		m.mu.Unlock()
		return false
	}
	delete(m.jobs, fileID)
	j.cancel()
	h := historyFrom(j.view(), j.by, db.JobStateCancelled, "", time.Now().Unix(), 0,
		transcribeSummary{File: j.File})
	hook := m.onDone
	m.mu.Unlock()
	hook.record(h)
	return true
}

// forget drops a finished job's record, so an error from an hour ago does
// not outlive the thing it was about.
func (m *transcriber) forget(fileID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[fileID]; ok && j.State != transcribeStateRunning {
		delete(m.jobs, fileID)
	}
}

// snapshot copies every transcription currently running into the shared
// job-queue shape (jobs.go). File is itself the job's one file, so it
// doubles as CurrentFile — resolved to a path and gated on canWrite by
// handleJobs, same as the batch registries' CurrentFile.
func (m *transcriber) snapshot() []jobView {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []jobView
	for _, j := range m.jobs {
		if j.State != transcribeStateRunning {
			continue
		}
		out = append(out, j.view())
	}
	return out
}

// view is this transcription in the shared job-queue shape — snapshot's
// copy while it runs, and the base of its history row once it stops.
func (j *transcribeJob) view() jobView {
	return jobView{
		ID:          "transcribe:" + j.File,
		Kind:        "transcribe",
		Title:       "Transcription",
		State:       j.State,
		Library:     j.Library,
		Percent:     j.Percent,
		CurrentFile: j.File,
		StartedAt:   j.StartedAt,
		Cancellable: true,
	}
}
