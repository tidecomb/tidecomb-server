// Background optional-component installs. A model file is hundreds of
// megabytes, so an install cannot be a synchronous request: it would be
// bound to a request context that dies when the admin navigates away, and
// it would give them no progress while it ran. Installs run detached and
// the UI polls, exactly as scans do (scanjob.go) — this is the third
// instance of that pattern, after scanner and converter.
//
// State is in-memory and per-process: a restart forgets any job. That is
// safe because the durable record of an install is the file on disk, which
// setup.Probe reports directly — a job entry only ever describes work in
// flight or the reason the last attempt failed.
package server

import (
	"context"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// Install job states, mirroring scanJob's vocabulary so the dashboard reads
// one set of words across both. "idle" covers succeeded and failed alike;
// which one it was is Error, and for success the real confirmation is the
// probe reporting the file present.
const (
	installStateRunning = "running"
	installStateIdle    = "idle"
)

// installJob is one component's install as observed by the API. Copied out
// under the installer's lock before being read, so a handler never reads a
// field a download goroutine is writing.
type installJob struct {
	Component  string
	State      string
	Done       int64 // bytes fetched so far
	Total      int64 // expected size, 0 when the registry pinned none
	StartedAt  int64 // unix seconds
	FinishedAt int64 // unix seconds
	Error      string

	// cancel stops this job's download. It is the one departure from
	// scanner/converter, neither of which can be interrupted: those finish
	// in seconds to minutes and cost only CPU, whereas an install started
	// by mistake spends an admin's bandwidth for as long as it takes. The
	// precedent for storing one is hls.Session.cancel.
	cancel context.CancelFunc

	by jobActor // who started it, for job history
}

// installer tracks the current or most recent install of each component.
// One install per component at a time; different components may install
// concurrently, since they write to different files.
type installer struct {
	mu     sync.Mutex
	jobs   map[string]*installJob
	onDone historyHook // jobhistory.go
}

func newInstaller() *installer { return &installer{jobs: map[string]*installJob{}} }

// begin claims the slot for name and returns the job plus the context its
// download must run under. ok is false when one is already in flight, and a
// caller that gets false must not start work.
//
// The returned *installJob is the identity token for progress and finish:
// it is handed to the goroutine that does the work and to nobody else, so
// a job that was cancelled and replaced cannot have its successor's state
// overwritten by the loser's late finish. Handlers read state through
// status, which copies.
func (m *installer) begin(parent context.Context, name string, total int64, by jobActor) (*installJob, context.Context, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[name]; ok && j.State == installStateRunning {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	j := &installJob{
		Component: name,
		State:     installStateRunning,
		Total:     total,
		StartedAt: time.Now().Unix(),
		cancel:    cancel,
		by:        by,
	}
	m.jobs[name] = j
	return j, ctx, true
}

// status returns a copy of the component's current or last job.
func (m *installer) status(name string) (installJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[name]
	if !ok {
		return installJob{}, false
	}
	return *j, true
}

// progress is setup.Install's onProgress sink, called from the download
// goroutine. It is a no-op once the job has been displaced, so a cancelled
// download still draining its body cannot move a successor's bar.
func (m *installer) progress(j *installJob, done int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.jobs[j.Component] == j {
		j.Done = done
	}
}

// finish marks the job done, recording its error if it had one, and hands
// the outcome to job history once the lock is released.
func (m *installer) finish(j *installJob, err error) {
	m.mu.Lock()
	if m.jobs[j.Component] != j {
		m.mu.Unlock()
		return // cancelled and forgotten (cancel recorded it), or already replaced
	}
	j.State = installStateIdle
	j.FinishedAt = time.Now().Unix()
	if err != nil {
		j.Error = err.Error()
	}
	state, msg := jobOutcome(err, false)
	h := historyFrom(j.view(), j.by, state, msg, j.FinishedAt, 0, nil)
	hook := m.onDone
	m.mu.Unlock()
	hook.record(h)
}

// cancel stops an in-flight install and forgets it, reporting whether there
// was one. The entry is dropped rather than marked failed: the admin who
// cancelled knows why it stopped, and leaving "install failed: context
// canceled" on the page would read as a fault rather than as their own
// deliberate act.
//
// The download goroutine's own cleanup removes the partial file — the temp
// is beside the destination and is only ever renamed into place after the
// checksum passes, so cancelling can never publish a half file.
//
// Forgetting is about the live registry slot only: job history still gets
// a cancelled row, written here because finish is a no-op once the entry
// is gone.
func (m *installer) cancel(name string) bool {
	m.mu.Lock()
	j, ok := m.jobs[name]
	if !ok || j.State != installStateRunning {
		m.mu.Unlock()
		return false
	}
	delete(m.jobs, name)
	j.cancel()
	h := historyFrom(j.view(), j.by, db.JobStateCancelled, "", time.Now().Unix(), 0, nil)
	hook := m.onDone
	m.mu.Unlock()
	hook.record(h)
	return true
}

// forget drops a finished job's record. Used when the asset is removed:
// the error from a install that failed an hour ago should not outlive the
// file it was about, or the page reports a fault for a component that is
// simply not installed.
func (m *installer) forget(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[name]; ok && j.State != installStateRunning {
		delete(m.jobs, name)
	}
}

// snapshot copies every install currently running into the shared
// job-queue shape (jobs.go). An install touches no library — Library and
// Libraries stay unset, so canSeeJob treats it as visible to any
// authenticated caller.
func (m *installer) snapshot() []jobView {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []jobView
	for _, j := range m.jobs {
		if j.State != installStateRunning {
			continue
		}
		out = append(out, j.view())
	}
	return out
}

// view is this install in the shared job-queue shape — snapshot's copy
// while it runs, and the base of its history row once it stops.
func (j *installJob) view() jobView {
	return jobView{
		ID:          "install:" + j.Component,
		Kind:        "install",
		Title:       "Install " + j.Component,
		State:       j.State,
		Done:        j.Done,
		Total:       j.Total,
		Percent:     percentOf(j.Done, j.Total),
		StartedAt:   j.StartedAt,
		Cancellable: true,
	}
}
