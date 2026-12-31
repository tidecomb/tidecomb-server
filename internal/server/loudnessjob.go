// The loudness job (TC-0266 stage 2) — the eleventh job registry, one job per
// library, modelled on scanjob.go. It measures the audio files that have no
// loudness record, and is started by (*Server).run after every successful scan,
// whoever started that.
//
// It is not a phase of the scan because it decodes whole files: holding scanGate
// for it would stop every other library's scan for as long as it takes. The jobs
// have a gate of their own instead, so two libraries are not measured side by
// side; one waiting there shows phase "queued", like a scan.
//
// It conflicts with nothing. It writes no file, and Store.SetLoudness refuses a
// result for a file that changed while it was being measured, so scans, cuts and
// edits need no guard against it.
package server

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/loudness"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// loudnessJob is one library's running job. A finished one is forgotten: what it
// did is in the files' records and the job history.
type loudnessJob struct {
	phase       string
	done, total int
	startedAt   int64
	result      scan.LoudnessResult

	by        jobActor
	cancel    context.CancelFunc
	cancelled bool
	// again: another scan of this library finished while the job ran, so its
	// list of files is out of date. It selects again before it ends.
	again bool
}

// loudnessRuns tracks the running jobs by library.
type loudnessRuns struct {
	mu     sync.Mutex
	jobs   map[string]*loudnessJob
	onDone historyHook // jobhistory.go
	gate   scanGate    // one library measured at a time

	available func(context.Context) bool
	measure   func(ctx context.Context, s *Server, lib config.Library, onProgress func(done, total int)) (scan.LoudnessResult, error)
}

func newLoudnessRuns() *loudnessRuns {
	return &loudnessRuns{
		jobs:      map[string]*loudnessJob{},
		available: loudness.Available,
		measure: func(ctx context.Context, s *Server, lib config.Library, onProgress func(done, total int)) (scan.LoudnessResult, error) {
			return scan.MeasureLoudness(ctx, s.store, lib, onProgress)
		},
	}
}

// begin claims the library's slot. When a job already holds it, that job is told
// to select its files again, and the caller must not start another.
func (r *loudnessRuns) begin(parent context.Context, library string, total int, by jobActor) (context.Context, *loudnessJob, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if j := r.jobs[library]; j != nil {
		j.again = true
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	j := &loudnessJob{phase: phaseQueued, total: total, startedAt: time.Now().Unix(), by: by, cancel: cancel}
	r.jobs[library] = j
	return ctx, j, true
}

// progress records how far j has got, and that it is no longer queued.
func (r *loudnessRuns) progress(j *loudnessJob, done, total int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j.phase, j.done, j.total = "", done, total
}

// finish adds one pass to the job and ends it, unless another pass is due, which
// it reports. Both are decided under one lock, so a scan that ends now either
// finds this job still running or starts its own.
func (r *loudnessRuns) finish(library string, j *loudnessJob, res scan.LoudnessResult, err error) (again bool) {
	r.mu.Lock()
	j.result.Add(res)
	if err == nil && !j.cancelled && j.again {
		j.again = false
		r.mu.Unlock()
		return true
	}
	j.cancel()
	if r.jobs[library] != j { // forgotten: its library was removed
		r.mu.Unlock()
		return false
	}
	delete(r.jobs, library)
	state, msg := jobOutcome(err, j.cancelled)
	h := historyFrom(j.view(library), j.by, state, msg, time.Now().Unix(), 0, j.result)
	hook := r.onDone
	r.mu.Unlock()
	hook.record(h)
	return false
}

// cancel stops a library's job, reporting whether there was one. Files already
// measured keep their numbers; the next scan carries on with the rest.
func (r *loudnessRuns) cancel(library string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[library]
	if j == nil {
		return false
	}
	j.cancelled = true
	j.cancel()
	return true
}

// forget stops a removed library's job and leaves no history row for it.
func (r *loudnessRuns) forget(library string) {
	if r.cancel(library) {
		r.mu.Lock()
		delete(r.jobs, library)
		r.mu.Unlock()
	}
}

// snapshot copies the running jobs into the shared job-queue shape.
func (r *loudnessRuns) snapshot() []jobView {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []jobView
	for lib, j := range r.jobs {
		out = append(out, j.view(lib))
	}
	return out
}

// view is this job in the shared job-queue shape. Several files are measured at
// once, so there is no single current file.
func (j *loudnessJob) view(library string) jobView {
	return jobView{
		ID: "loudness:" + library, Kind: "loudness", Title: "Measure loudness",
		State: scanStateRunning, Library: library, Phase: j.phase,
		Done: int64(j.done), Total: int64(j.total), Percent: percentOf(int64(j.done), int64(j.total)),
		StartedAt: j.startedAt, Cancellable: true,
	}
}

// startLoudness starts the job for lib when it has audio files to measure. It
// returns at once. by is whoever started the scan.
func (s *Server) startLoudness(lib config.Library, by jobActor) {
	n, err := s.store.CountLoudnessPending(s.ctx, lib.ID)
	if err != nil {
		if s.ctx.Err() == nil {
			slog.Warn("loudness: listing files to measure", "library", lib.ID, "err", err)
		}
		return
	}
	if n == 0 {
		return
	}
	if !s.loudness.available(s.ctx) {
		slog.Warn("loudness: not measured, because ffmpeg with its ebur128 filter was not found",
			"library", lib.ID, "files", n)
		return
	}
	ctx, j, ok := s.loudness.begin(s.ctx, lib.ID, n, by)
	if !ok {
		return
	}
	go s.runLoudness(ctx, lib, j)
}

// runLoudness is the job's goroutine.
func (s *Server) runLoudness(ctx context.Context, lib config.Library, j *loudnessJob) {
	r := s.loudness
	if err := r.gate.acquire(ctx); err != nil {
		r.finish(lib.ID, j, scan.LoudnessResult{}, err)
		return
	}
	defer r.gate.release()
	for {
		res, err := r.measure(ctx, s, lib, func(done, total int) { r.progress(j, done, total) })
		if !r.finish(lib.ID, j, res, err) {
			return
		}
	}
}
