// The read-only Job Queue aggregate (TC-0132,
// stage 3). There is no queue in the enqueue-then-drain sense — nothing in
// the server has a pending state (that item's finding 1) — so this is a
// view over the nine independent single-purpose job registries: scanner
// (scanjob.go), converter (convertjob.go), installer (setupjob.go),
// transcriber (transcribejob.go), transcribeBatch (transcribebatchjob.go),
// encodeApplyBatch (encodeapplyjob.go), cutter (cutjob.go, stage 7),
// similarRuns (similarjob.go, the similar-media item's stage 2),
// scanAll (scanalljob.go) and artworkRuns (artworkjob.go, TC-0228 stage 5:
// a tenth, so "nine" below is now ten) and loudness (loudnessjob.go, TC-0266:
// an eleventh).
//
// This file only aggregates, sorts and applies the access rules. It does
// not change what any registry stores or how it is written — each keeps
// its own snapshot() method, beside its own type, that copies its running
// jobs into the shared jobView shape under its own lock, matching the
// pattern its existing status()/running() methods already use. Not a
// refactor: no shared interface on the write path, no base type, no extra
// copy — the item's finding 7 already settled that question the other way,
// and stage 7's own cutter follows it a seventh time.
package server

import (
	"context"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/search"
)

// jobView is the one wire shape every job kind is copied into. Job id is
// "<kind>:<scope>" (e.g. "encode:global", "scan:<libid>",
// "transcribe:<fileid>") — stable and route-safe under encodeURIComponent,
// so stage 6's DELETE /api/jobs/{id} can dispatch on it without a lookup
// table.
type jobView struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Title   string `json:"title"`
	State   string `json:"state"`
	Library string `json:"library,omitempty"`
	// Libraries is set instead of Library by the four batch-style
	// registries (convert, transcribebatch, encode — install sets
	// neither, since it touches no library at all).
	Libraries []string `json:"libraries,omitempty"`
	Done      int64    `json:"done,omitempty"`
	Total     int64    `json:"total,omitempty"`
	Percent   int      `json:"percent,omitempty"`
	// CurrentFile holds a file id when a registry's snapshot() populates
	// it, and a resolved path by the time handleJobs writes the response
	// — see currentFilePath. A path is not public, so it never reaches
	// the wire unqualified.
	CurrentFile string `json:"current_file,omitempty"`
	// Phase is set by encode — "encoding", or "quality_check" while the
	// vidqc check runs after the commit (qualitycheck.go) — and by similar,
	// always "scanning". Clients show both of the latter as indeterminate
	// progress: neither vidqc nor czkawka reports any to a pipe. A scan and a
	// loudness job set "queued" while they wait for another of their kind.
	Phase       string `json:"phase,omitempty"`
	StartedAt   int64  `json:"started_at"`
	FinishedAt  int64  `json:"finished_at,omitempty"`
	Cancellable bool   `json:"cancellable"`
	Error       string `json:"error,omitempty"`
}

// jobsResponse is GET /api/jobs's body: the running jobs, plus the
// finished ones still inside the retention window (jobhistory.go).
// HistoryDays is the window in force, 0 when history is turned off, so a
// client can say "kept for 7 days" without also reading /api/settings.
type jobsResponse struct {
	Jobs        []jobView        `json:"jobs"`
	History     []jobHistoryView `json:"history"`
	HistoryDays int              `json:"history_days"`
}

// percentOf is 0 when total is not yet known — 0 means unknown, the same
// convention remux.Spec.Duration uses — else done/total clamped to
// [0,100].
func percentOf(done, total int64) int {
	if total <= 0 {
		return 0
	}
	if done < 0 {
		done = 0
	}
	p := done * 100 / total
	if p > 100 {
		p = 100
	}
	return int(p)
}

// canSeeJob reports whether id may see a job scoped to libs. A job with no
// library at all (an install) is visible to any authenticated caller; one
// scoped to one or more libraries is visible only if the caller can read
// every one of them — omitted entirely rather than 403'd, matching
// fileByID's no-existence-leak rule (server.go).
func canSeeJob(id identity, libs []string) bool {
	for _, lib := range libs {
		if !id.canRead(lib) {
			return false
		}
	}
	return true
}

// currentFilePath resolves a job's current-file id to its library path,
// for a caller allowed to see it. Empty when there is no current file, the
// id no longer resolves, or the caller lacks canWrite on the file's
// library — current_file is a path out of someone's library, gated like
// GET /api/libraries/{id}/events (libraries.go), which is gated that way
// for the same reason.
func (s *Server) currentFilePath(ctx context.Context, id identity, fileID string) string {
	if fileID == "" {
		return ""
	}
	results, _, err := search.Run(ctx, s.store, search.Query{ID: fileID})
	if err != nil || len(results) == 0 {
		return ""
	}
	rec := results[0]
	if !id.canWrite(rec.Library) {
		return ""
	}
	return rec.Path
}

// snapshotJobs aggregates every currently running job across all nine
// registries, unfiltered by caller access — handleJobs and handleJobLog
// both start here rather than each re-listing them, so a tenth registry
// only needs adding in one place.
func (s *Server) snapshotJobs() []jobView {
	var raw []jobView
	raw = append(raw, s.scans.snapshot()...)
	raw = append(raw, s.converts.snapshot()...)
	raw = append(raw, s.installs.snapshot()...)
	raw = append(raw, s.transcribes.snapshot()...)
	raw = append(raw, s.transcribeBatch.snapshot()...)
	raw = append(raw, s.encodeApply.snapshot()...)
	raw = append(raw, s.cuts.snapshot()...)
	raw = append(raw, s.similarRuns.snapshot()...)
	raw = append(raw, s.scanAll.snapshot()...)
	raw = append(raw, s.artworkRuns.snapshot()...)
	raw = append(raw, s.loudness.snapshot()...)
	return raw
}

// jobLibraries collects a jobView's library scope into one slice, Library
// first — the shape canSeeJob (and libDeletable-style per-library checks)
// wants, whether the job names one library or several.
func jobLibraries(j jobView) []string {
	libs := j.Libraries
	if j.Library != "" {
		libs = append([]string{j.Library}, libs...)
	}
	return libs
}

// handleJobs lists every currently running job across all nine registries,
// for the Job Queue page's polling. Not admin-gated — a non-admin with
// write access on a library can start an encode or a transcription, and
// must be able to see it running.
func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	ctx := r.Context()

	// Empty, never nil: a nil slice marshals to null and a client that
	// reasonably reads jobs.length then throws — serverinfo.go's own rule
	// for the same shape of response.
	jobs := []jobView{}
	for _, j := range s.snapshotJobs() {
		if !canSeeJob(id, jobLibraries(j)) {
			continue
		}
		j.CurrentFile = s.currentFilePath(ctx, id, j.CurrentFile)
		jobs = append(jobs, j)
	}
	sort.Slice(jobs, func(i, k int) bool { return jobs[i].StartedAt > jobs[k].StartedAt })

	// History failing to load must not take the live list down with it:
	// the running jobs are the part of this page someone may need in order
	// to cancel something.
	history, err := s.jobHistoryFor(ctx, id, jobs)
	if err != nil {
		slog.Warn("listing job history failed", "err", err)
	}
	historyDays := 0
	if enabled, days := s.store.JobHistoryRetention(ctx); enabled {
		historyDays = days
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, jobsResponse{Jobs: jobs, History: history, HistoryDays: historyDays})
}

// jobLogTail dispatches a job id's captured output to the one registry that
// owns that kind's own remux.Spec.OnOutput wiring: encodeApply (via
// ApplyProfileFile, encodeapply.go) and cutter (via smartcut.Write, for a
// smart cut only — videocut.go, stage 7's own follow-up: "report status
// just like encode/apply-profile"). scope is the id's own file/scope
// segment, needed only by cutter's per-file lookup; encodeApply ignores it
// (its one job is server-wide). The other four job kinds don't shell out
// through remux.Run at all (scan, convert and install run their own tools
// directly; transcribe/transcribeBatch go through internal/whisper, whose
// own stderrSink reports only a percentage, not lines — see that package),
// so their jobs simply have no output to show yet; this returns "" for
// them rather than guessing at a line format they've never produced.
func (s *Server) jobLogTail(kind, scope string, n int) string {
	switch kind {
	case "encode":
		return s.encodeApply.logTail(n)
	case "cut":
		return s.cuts.logTail(scope, n)
	default:
		return ""
	}
}

// handleJobLog returns the tail of a job's captured output, for the detail
// page (job-queue item stage 5). Modelled on handleServerLog: refused while
// impersonating (job output can name paths from any library the job
// touches, the same reason current_file is gated — an admin who wants it
// can stop impersonating and ask as themselves), text/plain, no-store.
//
// A job the caller cannot see — because it does not exist, or exists on a
// library they cannot read — is 404, not 403: the same no-existence-leak
// rule GET /api/jobs already applies (canSeeJob), reused here via
// snapshotJobs rather than a second access path.
func (s *Server) handleJobLog(w http.ResponseWriter, r *http.Request) {
	if caller(r).impersonated {
		jsonError(w, http.StatusForbidden, "stop impersonating to read a job's log")
		return
	}
	id := caller(r)
	jobID := r.PathValue("id")

	found := s.findVisibleJob(id, jobID)
	if found == nil {
		jsonError(w, http.StatusNotFound, "job not found")
		return
	}

	lines := maxJobLogLines
	if n, err := strconv.Atoi(r.URL.Query().Get("lines")); err == nil && n > 0 && n < maxJobLogLines {
		lines = n
	}
	kind, scope, _ := strings.Cut(jobID, ":")

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(s.jobLogTail(kind, scope, lines)))
}

// findVisibleJob looks up one job by id among every currently running job,
// applying the same no-existence-leak rule GET /api/jobs does: a job on a
// library the caller cannot read comes back nil, indistinguishable from one
// that does not exist at all. Shared by handleJobLog and handleJobCancel so
// there is exactly one lookup-plus-visibility-check to keep in step with
// snapshotJobs, rather than each re-deriving it.
func (s *Server) findVisibleJob(id identity, jobID string) *jobView {
	for _, j := range s.snapshotJobs() {
		if j.ID == jobID {
			if !canSeeJob(id, jobLibraries(j)) {
				return nil
			}
			return &j
		}
	}
	return nil
}

// canCancelJob reports whether id may cancel a job of the given kind
// scoped to libs. Every library-scoped kind follows the precedent at
// transcribe.go's handleTranscribeBatchCancel: canWrite is required on
// every library the job touches, not just one, since a batch pass can span
// several with the caller holding a different role on each. install has no
// library at all — every other install/setup route is adminOnly
// (server.go), so cancelling one through this dispatcher holds the same
// bar rather than opening a side door for a non-admin. similar is the same
// case: it carries no library scope, and starting one is adminOnly.
func canCancelJob(id identity, kind string, libs []string) bool {
	if kind == "install" || kind == "similar" {
		return id.admin
	}
	for _, lib := range libs {
		if !id.canWrite(lib) {
			return false
		}
	}
	return true
}

// jobStateCancelled is a synthesized terminal state for handleJobCancel's
// response, used only when the underlying registry forgets a cancelled job
// outright (install, transcribe — see their own cancel doc comments) rather
// than leaving it in place with a running state until the worker notices,
// the way the three batch-style registries do. It is never written by any
// registry's own snapshot() — this is the one place jobView is built by
// hand rather than copied from one.
const jobStateCancelled = "cancelled"

// handleJobCancel stops a cancellable job (job-queue item stage 6),
// dispatching on the id's <kind> prefix to the one registry that already
// owns that job's cancel machinery — the same read-side aggregation
// posture as handleJobLog's jobLogTail, not a shared interface on the
// write path (finding 7, this file's own header).
//
// A job the caller cannot see is 404 (findVisibleJob), the same
// no-existence-leak rule the list and the log apply. One that is visible
// but not cancellable (scan has no cancel method yet) is 409, since naming
// the job already told the caller it exists. A caller who can see the job
// but lacks the write access canCancelJob requires is 403.
//
// Always 200 with the job, never a bare 204 (encodeapply.go's existing
// handleEncodeApplyCancel does the same) — for the three batch-style
// registries (convert, transcribebatch, encode) the worker has not
// necessarily noticed yet, so this re-snapshots and echoes back whatever
// state it now finds, same as handleEncodeApplyCancel always did; for
// install/transcribe/cut, whose own cancel() forgets the job immediately
// (see their doc comments), there is nothing left to re-snapshot, so the
// pre-cancel copy is echoed back with State overwritten to
// jobStateCancelled rather than the request failing.
func (s *Server) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	jobID := r.PathValue("id")

	found := s.findVisibleJob(id, jobID)
	if found == nil {
		jsonError(w, http.StatusNotFound, "job not found")
		return
	}
	if !found.Cancellable {
		jsonError(w, http.StatusConflict, "this job cannot be cancelled")
		return
	}
	if !canCancelJob(id, found.Kind, jobLibraries(*found)) {
		jsonError(w, http.StatusForbidden, "write access required")
		return
	}

	kind, scope, _ := strings.Cut(jobID, ":")
	var cancelled bool
	switch kind {
	case "convert":
		cancelled = s.converts.cancel()
	case "install":
		cancelled = s.installs.cancel(scope)
	case "transcribe":
		cancelled = s.transcribes.cancel(scope)
	case "transcribebatch":
		cancelled = s.transcribeBatch.cancel()
	case "encode":
		cancelled = s.encodeApply.cancel()
	case "cut":
		cancelled = s.cuts.cancel(scope)
	case "similar":
		cancelled = s.similarRuns.cancel()
	case "scanall":
		cancelled = s.scanAll.cancel()
	case "artwork":
		cancelled = s.artworkRuns.cancel()
	case "loudness":
		cancelled = s.loudness.cancel(scope)
	}
	if !cancelled {
		// found.Cancellable was true a moment ago, so this is the worker
		// finishing in the gap between that snapshot and this dispatch,
		// not a caller error.
		jsonError(w, http.StatusConflict, "job already finished")
		return
	}
	slog.Info("job cancelled", "job", jobID, "user", id.username)

	if again := s.findVisibleJob(id, jobID); again != nil {
		again.CurrentFile = s.currentFilePath(r.Context(), id, again.CurrentFile)
		writeJSON(w, *again)
		return
	}
	found.State = jobStateCancelled
	found.CurrentFile = ""
	writeJSON(w, *found)
}
