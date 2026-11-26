package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/nice"
	"github.com/tidecomb/tidecomb-server/internal/transcribe"
	"github.com/tidecomb/tidecomb-server/internal/whisper"
)

// transcribeOptions builds the options every transcription on this server
// runs with. One place, so the model resolution cannot drift between the
// handler that starts a job and any check made before offering the action.
func (s *Server) transcribeOptions() transcribe.Options {
	return transcribe.Options{
		DataDir:       s.dataDir,
		ModelOverride: s.whisperModel,
		// ⚠️ whisper-cli defaults to 4 threads whatever the machine has,
		// and the encoder scales well with them — measured 1918 ms at one
		// thread against 555 ms at eight on the same CPU. Leaving the
		// default in place silently wastes most of a bigger box.
		//
		// NumCPU rather than a fraction: transcription already runs under
		// internal/nice, so it yields to anything that wants the CPU
		// rather than needing headroom reserved for it.
		Threads: runtime.NumCPU(),
	}
}

// transcribeBatchOptions is transcribeOptions with one difference: every
// exec this pass makes runs at nice.BatchLevel rather than the configured
// default, so an unattended pass over a selection yields the CPU to an
// interactive single-file request rather than competing with it evenly —
// see whisper.Options.NiceLevel for the mechanism.
func (s *Server) transcribeBatchOptions() transcribe.Options {
	opt := s.transcribeOptions()
	opt.NiceLevel = nice.BatchLevel()
	return opt
}

// handleTranscribe starts a transcription, detached, and replies 202 with
// the job.
//
// Write access, not read: this rewrites the file. Everything that can be
// checked before minutes of CPU are spent is checked here, because the
// alternative is an error that arrives after the user has been watching a
// progress bar.
func (s *Server) handleTranscribe(w http.ResponseWriter, r *http.Request) {
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	if !caller(r).canWrite(f.Library) {
		jsonError(w, http.StatusForbidden, "write access required")
		return
	}
	lib, err := s.library(r.Context(), f.Library)
	if err != nil {
		s.internalError(w, err)
		return
	}

	// The two halves of "can this server transcribe" are reported apart,
	// because the remedies differ: a missing binary is a rebuild of the
	// image or bundle, a missing model is one click on Settings > Setup.
	opt := s.transcribeOptions()
	if !transcribe.Ready(opt) {
		jsonError(w, http.StatusServiceUnavailable, transcribeUnavailable())
		return
	}
	if !transcribe.Supported(f.Path) {
		jsonError(w, http.StatusBadRequest,
			"a transcript can only be stored in an MP4-family file — convert this one first")
		return
	}
	if !mounted(lib.Path) {
		jsonError(w, http.StatusConflict, "library path is not mounted")
		return
	}
	if !pathWritable(lib.Path) {
		jsonError(w, http.StatusConflict,
			"library is not writable by the server: mount it read-write and run the container as a user that owns the media files")
		return
	}

	// ⚠️ The scan/transcribe interlock. A transcript rewrites the file and
	// re-states its record; a scan walking the same library concurrently
	// can read the half-old, half-new state and purge-then-re-add the
	// record, losing its id and every collection membership keyed on it.
	// This is the same hazard the conversion pass guards against, and the
	// reverse direction is guarded in handleLibraryScan.
	if s.scans.running(f.Library) {
		jsonError(w, http.StatusConflict, "a scan is running in this library — wait for it to finish")
		return
	}
	if s.converts.runningFor(f.Library) {
		jsonError(w, http.StatusConflict, "a photo conversion is running in this library — wait for it to finish")
		return
	}
	// The batch queue (transcribebatchjob.go) and this single-file action
	// are otherwise allowed to run at once — batch runs at
	// nice.BatchLevel so it yields to exactly this kind of request — but
	// not against the same file: transcribing it twice at once would race
	// two writers on the same rewrite. A batch pass that has not yet
	// reached this file is unaffected; runTranscribeBatch makes the same
	// check in the other direction.
	if s.transcribeBatch.processing(f.ID) {
		jsonError(w, http.StatusConflict,
			"this file is being transcribed as part of a batch — wait for it to finish")
		return
	}

	job, ctx, busy := s.transcribes.begin(s.ctx, f.ID, f.Library, actorOf(caller(r)))
	if job == nil {
		if busy == f.ID {
			jsonError(w, http.StatusConflict, "this file is already being transcribed")
		} else {
			// Named, not just "busy": one at a time is a deliberate policy
			// (a transcription saturates the machine) and the person
			// waiting deserves to know what for.
			jsonError(w, http.StatusConflict,
				"another file is being transcribed — only one runs at a time")
		}
		return
	}
	opt.OnProgress = func(pct int) { s.transcribes.progress(job, pct) }

	// The server-lifetime context, not the request's: a client that
	// navigates away must not cancel a job that is minutes from rewriting
	// a large file, but shutdown must — and so must the Cancel button,
	// which is why begin derives a per-job cancel from it.
	go func() {
		slog.Info("transcribing", "library", f.Library, "file", f.ID, "path", f.Path)
		res, err := transcribe.Run(ctx, s.store, *lib, f.ID, opt)
		switch {
		case err == nil && res.Written:
			slog.Info("transcribed", "file", f.ID, "cues", res.Cues, "language", res.Language)
		case err == nil:
			slog.Info("transcribed, but no speech was found", "file", f.ID)
		case errors.Is(err, transcribe.ErrWrittenNotIndexed):
			// Louder than an ordinary failure: the file HAS changed and the
			// record has not, so the next scan will see it as modified.
			slog.Error("transcript written but the index update failed",
				"file", f.ID, "path", f.Path, "err", err)
		default:
			slog.Error("transcription failed", "file", f.ID, "err", err)
		}
		s.transcribes.finish(job, res, err)
	}()

	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, *job)
}

// handleTranscribeStatus reports a file's current or most recent
// transcription, for progress polling.
//
// Read access is enough — seeing that a job is running is not a write — and
// a file never transcribed in this process returns an idle job rather than
// 404, so a client polling does not have to special-case the answer it is
// most likely to get.
func (s *Server) handleTranscribeStatus(w http.ResponseWriter, r *http.Request) {
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	if !caller(r).canRead(f.Library) {
		jsonError(w, http.StatusForbidden, "access required")
		return
	}
	job, ok := s.transcribes.status(f.ID)
	if !ok {
		job = transcribeJob{File: f.ID, Library: f.Library, State: transcribeStateIdle}
	}
	writeJSON(w, job)
}

// handleTranscribeCancel stops an in-flight transcription, or clears a
// finished job's recorded error when there is nothing running.
//
// Write access, because it acts on a write operation. Cancelling is not a
// failure: the job is forgotten rather than marked failed, so the page does
// not show a fault for the user's own deliberate act. The file is untouched
// either way — internal/subwrite renames into place only after ffmpeg has
// succeeded.
func (s *Server) handleTranscribeCancel(w http.ResponseWriter, r *http.Request) {
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	if !caller(r).canWrite(f.Library) {
		jsonError(w, http.StatusForbidden, "write access required")
		return
	}
	if s.transcribes.cancel(f.ID) {
		slog.Info("transcription cancelled", "file", f.ID, "path", f.Path)
	} else {
		s.transcribes.forget(f.ID)
	}
	writeJSON(w, transcribeJob{File: f.ID, Library: f.Library, State: transcribeStateIdle})
}

// Batch transcribe statuses. "planned" is the only one the pass acts on;
// the rest explain why a file is left as it is. The three library-level
// reasons are aliases of delete's, which convert.go already reuses the
// same way — transcribing touches bytes on exactly the same terms (write
// access, a mounted library, a writable mount).
const (
	tbPlanned      = "planned"
	tbNotSupported = "not_supported" // container isn't MP4-family — see transcribe.Supported
	tbNoBackend    = "no_backend"    // whisper-cli or a model is unavailable
	tbNoAccess     = delNoAccess
	tbOffline      = delOffline
	tbNotWritable  = delNotWritable
	tbError        = delError
)

// transcribeBatchItem is the plan (and preview) for one file: where it is
// and whether it can be transcribed.
type transcribeBatchItem struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type transcribeBatchSummaryResp struct {
	Count   int                   `json:"count"`   // files in the (capped) selection
	Planned int                   `json:"planned"` // how many would actually transcribe
	Bytes   int64                 `json:"bytes"`   // current size of the planned files
	Capped  bool                  `json:"capped"`
	Ready   bool                  `json:"ready"` // whisper-cli and a model both resolve
	Items   []transcribeBatchItem `json:"items"`
}

type transcribeBatchRequest struct {
	Selector selector `json:"selector"`
}

// resolveTranscribeBatch decodes the body and resolves the selection.
// Unlike resolveConvert there is no per-request parameter to validate —
// a batch pass runs with the server's own transcribe options, the same
// ones the interactive action uses (transcribeBatchOptions) — so this is
// a thin wrapper kept mainly so the summary and start handlers decode the
// same body the same way.
func (s *Server) resolveTranscribeBatch(r *http.Request) (files []db.File, capped bool, code int, msg string) {
	var req transcribeBatchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, false, http.StatusBadRequest, "invalid JSON body"
	}
	return s.filesForSelector(r.Context(), caller(r), req.Selector)
}

// handleTranscribeBatchSummary previews which selected files would be
// transcribed, without starting anything.
func (s *Server) handleTranscribeBatchSummary(w http.ResponseWriter, r *http.Request) {
	files, capped, code, msg := s.resolveTranscribeBatch(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	ready := transcribe.Ready(s.transcribeOptions())
	items, _ := s.buildTranscribeBatchPlan(r.Context(), caller(r), files, ready)
	planned, bytes := 0, int64(0)
	for _, it := range items {
		if it.Status == tbPlanned {
			planned++
			bytes += it.Size
		}
	}
	writeJSON(w, transcribeBatchSummaryResp{
		Count: len(files), Planned: planned, Bytes: bytes, Capped: capped,
		Ready: ready, Items: items,
	})
}

// handleTranscribeBatch starts a serial pass over every "planned" file and
// returns 202 with the job. Like handleConvert, the work runs detached
// (transcribebatchjob.go / runTranscribeBatch) under the server's
// lifetime context: a selection of any real size takes far longer than a
// client will hold a request open, and a disconnect must not stop it
// partway.
func (s *Server) handleTranscribeBatch(w http.ResponseWriter, r *http.Request) {
	files, capped, code, msg := s.resolveTranscribeBatch(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	if capped {
		jsonError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("selection too large (over %d files) — narrow the filter", maxBatch))
		return
	}
	if !transcribe.Ready(s.transcribeOptions()) {
		jsonError(w, http.StatusServiceUnavailable, transcribeUnavailable())
		return
	}

	ctx := r.Context()
	items, libs := s.buildTranscribeBatchPlan(ctx, caller(r), files, true)
	byID := make(map[string]db.File, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}

	// Same interlock handleTranscribe applies for a single file, checked
	// once up front for every library this pass touches — a scan or a
	// photo conversion reading or rewriting these files while this pass
	// also rewrites them would race on the same records. Unlike the
	// single-file action this does not also check s.transcribes: an
	// interactive request is welcome to run alongside this pass (that is
	// the entire point of nice.BatchLevel) and is guarded per-file inside
	// runTranscribeBatch instead, where skipping one file need not fail
	// the whole selection.
	for libID := range libs {
		if s.scans.running(libID) {
			jsonError(w, http.StatusConflict,
				fmt.Sprintf("library %s is being scanned — wait for it to finish", libID))
			return
		}
		if s.converts.runningFor(libID) {
			jsonError(w, http.StatusConflict,
				fmt.Sprintf("library %s is being converted — wait for it to finish", libID))
			return
		}
	}

	planned := 0
	for _, it := range items {
		if it.Status == tbPlanned {
			planned++
		}
	}
	libIDs := make([]string, 0, len(libs))
	for libID := range libs {
		libIDs = append(libIDs, libID)
	}
	batchCtx, started := s.transcribeBatch.begin(s.ctx, planned, libIDs, actorOf(caller(r)))
	if !started {
		jsonError(w, http.StatusConflict, "a transcription batch is already running")
		return
	}
	go s.runTranscribeBatch(batchCtx, items, byID, libs)

	w.WriteHeader(http.StatusAccepted)
	job, _ := s.transcribeBatch.status()
	writeJSON(w, job)
}

// handleTranscribeBatchStatus reports the current or most recent batch
// pass, for the dashboard's progress polling. There is one pass
// server-wide, so it takes no id; any authenticated caller may see that
// one is running, the same posture handleConvertStatus takes.
func (s *Server) handleTranscribeBatchStatus(w http.ResponseWriter, r *http.Request) {
	job, ok := s.transcribeBatch.status()
	// A pass the caller cannot see (canSeeJob, as the Jobs API) reads as
	// idle (TC-0182 finding 6).
	if !ok || !canSeeJob(caller(r), job.Libraries) {
		writeJSON(w, transcribeBatchJob{State: transBatchStateIdle})
		return
	}
	writeJSON(w, job)
}

// handleTranscribeBatchCancel stops an in-flight pass. Write access is
// required on every library the pass is touching — there is no single
// file to check against, as the interactive cancel checks, since one pass
// can span several libraries with different callers holding different
// roles on each. That is canCancelJob, shared with DELETE /api/jobs/{id};
// a pass the caller cannot see answers idle and is left alone.
func (s *Server) handleTranscribeBatchCancel(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	if job, ok := s.transcribeBatch.status(); ok {
		if !canSeeJob(id, job.Libraries) {
			writeJSON(w, transcribeBatchJob{State: transBatchStateIdle})
			return
		}
		if job.State == transBatchStateRunning && !canCancelJob(id, "transcribebatch", job.Libraries) {
			jsonError(w, http.StatusForbidden, "write access required")
			return
		}
	}
	if s.transcribeBatch.cancel() {
		slog.Info("transcription batch cancelled")
	}
	job, ok := s.transcribeBatch.status()
	if !ok {
		job = transcribeBatchJob{State: transBatchStateIdle}
	}
	writeJSON(w, job)
}

// buildTranscribeBatchPlan computes, for each file, whether it can be
// transcribed, resolving each library once. It performs no mutation. The
// returned map holds the libraries the plan touches, so the caller can
// hand them to the detached worker without re-resolving them against a
// request context that is about to be cancelled — same reasoning as
// buildConvertPlan.
func (s *Server) buildTranscribeBatchPlan(ctx context.Context, id identity, files []db.File, ready bool) ([]transcribeBatchItem, map[string]*config.Library) {
	type libState struct {
		lib    *config.Library
		reason string // "" = writable
	}
	cache := map[string]libState{}
	libs := map[string]*config.Library{}
	resolve := func(libID string) libState {
		if st, ok := cache[libID]; ok {
			return st
		}
		// Same gate a transcript actually needs: write access, a mounted
		// library, a writable mount — no structure template, so
		// libDeletable is the right reuse, exactly as convert.go already
		// found.
		lib, reason := s.libDeletable(ctx, id, libID)
		st := libState{lib: lib, reason: reason}
		cache[libID] = st
		if reason == "" {
			libs[libID] = lib
		}
		return st
	}

	items := make([]transcribeBatchItem, 0, len(files))
	for _, f := range files {
		it := transcribeBatchItem{ID: f.ID, Path: f.Path, Size: f.Size}
		if !ready {
			it.Status = tbNoBackend
			items = append(items, it)
			continue
		}
		// mp4Exts-only, exactly as transcribe.Run itself enforces — a
		// photo's extension never matches, so this alone is what excludes
		// photos from a mixed-kind selection without a separate kind check.
		if !transcribe.Supported(f.Path) {
			it.Status = tbNotSupported
			items = append(items, it)
			continue
		}
		st := resolve(f.Library)
		if st.reason != "" {
			it.Status = st.reason
			items = append(items, it)
			continue
		}
		it.Status = tbPlanned
		items = append(items, it)
	}
	return items, libs
}

// runTranscribeBatch performs the pass **serially** — one file at a time,
// never in parallel with itself, unlike runConvert's worker pool. A
// transcription saturates whatever compute backend the server has, so
// several at once would not finish sooner, only compete with each other;
// see transcribebatchjob.go's package comment. It never aborts on one bad
// file: a plausible selection of a few hundred files will contain
// something whisper-cli chokes on, and losing the rest of the pass to it
// would be absurd.
func (s *Server) runTranscribeBatch(ctx context.Context, items []transcribeBatchItem,
	byID map[string]db.File, libs map[string]*config.Library) {

	res := &transcribeBatchResult{Requested: len(items), Skipped: []batchItem{}, Failed: []batchItem{}}
	opt := s.transcribeBatchOptions()
	done := 0

	for _, it := range items {
		if it.Status != tbPlanned {
			reason := it.Status
			if it.Reason != "" {
				reason = it.Reason
			}
			res.Skipped = append(res.Skipped, batchItem{Path: it.Path, Reason: reason})
			done++
			s.transcribeBatch.progress(done, "")
			continue
		}
		if ctx.Err() != nil {
			// Cancelled, or the server is shutting down — runConvert's
			// shutdown case is the same shape, but this pass has a Cancel
			// button too, so "stopped" covers both without guessing which.
			res.Skipped = append(res.Skipped,
				batchItem{Path: it.Path, Reason: "stopped before this file was reached"})
			done++
			s.transcribeBatch.progress(done, "")
			continue
		}
		// The interactive action may be transcribing this exact file right
		// now — the one case nice.BatchLevel does not resolve on its own,
		// since two writers of the same file would race on the rewrite
		// rather than merely compete for CPU. Skipped, not failed: this
		// file simply was not this pass's to take, the same posture
		// handleTranscribe takes in the other direction.
		if j, running := s.transcribes.status(it.ID); running && j.State == transcribeStateRunning {
			res.Skipped = append(res.Skipped,
				batchItem{Path: it.Path, Reason: "already being transcribed interactively"})
			done++
			s.transcribeBatch.progress(done, "")
			continue
		}

		s.transcribeBatch.progress(done, it.ID)
		lib := libs[byID[it.ID].Library]
		if lib == nil {
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: "unknown library"})
			done++
			s.transcribeBatch.progress(done, "")
			continue
		}

		result, err := transcribe.Run(ctx, s.store, *lib, it.ID, opt)
		done++
		s.transcribeBatch.progress(done, "")
		switch {
		case err == nil && result.Written:
			res.Transcribed++
			slog.Info("transcribed (batch)", "file", it.ID, "cues", result.Cues, "language", result.Language)
		case err == nil:
			// No speech found is a completed outcome, not a failure — the
			// same distinction handleTranscribe's job.Written makes.
			res.Transcribed++
			slog.Info("transcribed, no speech found (batch)", "file", it.ID)
		case errors.Is(err, transcribe.ErrWrittenNotIndexed):
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: err.Error()})
			slog.Error("transcript written but the index update failed (batch)",
				"file", it.ID, "path", it.Path, "err", err)
		default:
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: err.Error()})
			slog.Error("transcription failed (batch)", "file", it.ID, "err", err)
		}
	}

	s.transcribeBatch.finish(res, nil)
}

// transcribeUnavailable explains which half is missing, since the two have
// different remedies: a missing binary means the image or bundle was built
// without it and nothing can be done at runtime, whereas a missing model is
// one click away on Settings > Setup.
func transcribeUnavailable() string {
	if !whisper.Available() {
		return "speech-to-text is not available: whisper-cli is not installed on this server"
	}
	return "speech-to-text is not available: no model is installed — install one from Settings > Setup"
}
