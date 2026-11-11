package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/photoconvert"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// Convert statuses. "planned" is the only one the apply step acts on; the
// rest explain why a file is left as it is. The three library-level
// reasons are aliases of the delete statuses that own them (delete.go):
// converting touches bytes on exactly the same terms — write access, a
// mounted library, a writable mount — and it needs no structure template,
// so libDeletable is the gate, not libOrganizable.
const (
	convPlanned       = "planned"
	convAlreadyTarget = "already_target" // already in the requested format
	convNotPhoto      = "not_photo"      // video/audio: use `tidecomb convert`
	convDestExists    = "dest_exists"    // the target name is taken on disk
	convNoBackend     = "no_backend"     // no vips/sips installed
	convNoAccess      = delNoAccess
	convOffline       = delOffline
	convNotWritable   = delNotWritable
	convError         = delError
)

// convertItem is the plan (and preview) for one file: where it is, what it
// would become, and whether it can.
type convertItem struct {
	ID     string `json:"id"`
	Path   string `json:"path"`         // relative to the library
	To     string `json:"to,omitempty"` // library-relative target path
	Size   int64  `json:"size"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type convertSummaryResp struct {
	Count   int           `json:"count"`   // files in the (capped) selection
	Planned int           `json:"planned"` // how many would actually convert
	Bytes   int64         `json:"bytes"`   // current size of the planned files
	Capped  bool          `json:"capped"`  // selection exceeded maxBatch
	Format  string        `json:"format"`
	Backend string        `json:"backend"` // "" when nothing is installed
	Items   []convertItem `json:"items"`
}

type convertResult struct {
	Requested int         `json:"requested"`
	Converted int         `json:"converted"`
	Skipped   []batchItem `json:"skipped"`
	Failed    []batchItem `json:"failed"`
}

// convertRequest is the shared envelope: a selector plus the target
// format and encoder quality.
type convertRequest struct {
	Selector selector `json:"selector"`
	Format   string   `json:"format"`
	Quality  int      `json:"quality"`
}

// resolveConvert decodes the body and resolves the selection, validating
// the format up front so a bad one is a bad request rather than a per-file
// failure repeated across the whole batch.
func (s *Server) resolveConvert(r *http.Request) (files []db.File, capped bool,
	format photoconvert.Format, quality int, code int, msg string) {

	var req convertRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, false, "", 0, http.StatusBadRequest, "invalid JSON body"
	}
	format, err := photoconvert.ParseFormat(req.Format)
	if err != nil {
		return nil, false, "", 0, http.StatusBadRequest, err.Error()
	}
	if req.Quality < 0 || req.Quality > 100 {
		return nil, false, "", 0, http.StatusBadRequest,
			"quality must be between 1 and 100 (omit it for the default)"
	}
	files, capped, code, msg = s.filesForSelector(r.Context(), caller(r), req.Selector)
	return files, capped, format, req.Quality, code, msg
}

// handleConvertSummary previews what each selected file would convert to,
// without touching the filesystem.
func (s *Server) handleConvertSummary(w http.ResponseWriter, r *http.Request) {
	files, capped, format, _, code, msg := s.resolveConvert(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	items, _ := s.buildConvertPlan(r.Context(), caller(r), files, format)
	planned, bytes := 0, int64(0)
	for _, it := range items {
		if it.Status == convPlanned {
			planned++
			bytes += it.Size
		}
	}
	writeJSON(w, convertSummaryResp{
		Count:   len(files),
		Planned: planned,
		Bytes:   bytes,
		Capped:  capped,
		Format:  string(format),
		Backend: photoconvert.BackendName(),
		Items:   items,
	})
}

// handleConvert starts the conversion of every "planned" file and returns
// 202 with the job. The work runs detached (convertjob.go) under the
// server's lifetime context: a develop of a few hundred RAW files takes far
// longer than any client will hold a request open, and a disconnect must
// not stop it half way.
func (s *Server) handleConvert(w http.ResponseWriter, r *http.Request) {
	files, capped, format, quality, code, msg := s.resolveConvert(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	if capped {
		jsonError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("selection too large (over %d files) — narrow the filter", maxBatch))
		return
	}
	if !photoconvert.Available() {
		jsonError(w, http.StatusConflict, photoconvert.ErrNoBackend.Error())
		return
	}
	if !photoconvert.Supports(format) {
		jsonError(w, http.StatusConflict,
			fmt.Sprintf("%s cannot write %s on this server", photoconvert.BackendName(), format))
		return
	}

	ctx := r.Context()
	items, libs := s.buildConvertPlan(ctx, caller(r), files, format)
	byID := make(map[string]db.File, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}

	// A scan reading a library while its files are being replaced would
	// index half-written output and, worse, add the converted file as a new
	// record before the conversion moves the old one onto it — which is the
	// one thing this action exists to prevent. Refuse rather than serialize:
	// a scan is minutes, a convert is an hour, and neither should silently
	// wait on the other.
	for libID := range libs {
		if s.scans.running(libID) {
			jsonError(w, http.StatusConflict,
				fmt.Sprintf("library %s is being scanned — wait for it to finish", libID))
			return
		}
	}

	planned := 0
	for _, it := range items {
		if it.Status == convPlanned {
			planned++
		}
	}
	libIDs := make([]string, 0, len(libs))
	for libID := range libs {
		libIDs = append(libIDs, libID)
	}
	ctx, started := s.converts.begin(s.ctx, string(format), quality, planned, photoconvert.BackendName(), libIDs, actorOf(caller(r)))
	if !started {
		jsonError(w, http.StatusConflict, "a conversion is already running")
		return
	}
	// Libraries are resolved before the handler returns, so the worker
	// never touches the request context (which is cancelled the moment the
	// response is written) — it runs under ctx instead, derived from the
	// server's own lifetime context so a DELETE /api/jobs/{id} cancel
	// (job-queue item stage 6) can stop it too.
	go s.runConvert(ctx, items, byID, libs, format, quality)

	w.WriteHeader(http.StatusAccepted)
	job, _ := s.converts.status()
	writeJSON(w, job)
}

// handleConvertStatus reports the current or most recent conversion, for
// the dashboard's progress polling. There is one pass server-wide, so it
// takes no id; any authenticated caller may see that one is running.
//
// A server that has converted nothing in this process returns an idle job
// rather than 404 — "nothing is running" is the useful answer, and a 404
// would only have to be special-cased into it by the client.
func (s *Server) handleConvertStatus(w http.ResponseWriter, r *http.Request) {
	job, ok := s.converts.status()
	// A pass the caller cannot see (canSeeJob, as the Jobs API) reads as
	// idle, so its result's paths stay with those who can read them
	// (TC-0182 finding 6).
	if !ok || !canSeeJob(caller(r), job.Libraries) {
		writeJSON(w, convertJob{State: convStateIdle, Backend: photoconvert.BackendName()})
		return
	}
	writeJSON(w, job)
}

// DefaultConvertWorkers is how many files convert at once when nothing says
// otherwise: **half the cores**, and never more than 8.
//
// There is no formula that is right everywhere, because the binding
// constraint moves with the machine. Whether parallelism helps at all
// depends on something undetectable — whether the encoder threads
// internally — and it was measured both ways on the same code:
//
//   - libheif/x265 on a Mac spreads one still over ~8 threads, so four
//     concurrent conversions finish in 8.3 s against 9.1 s sequentially:
//     nothing left to recover.
//   - the same libheif in the project's container cannot allocate an x265
//     thread pool at all ("No thread pool allocated, --wpp disabled"), so
//     each still pins **one** core and the rest idle. There parallelism is
//     worth most of a 10x.
//
// Half rather than all, because a media server is usually not the only
// thing on the box, and in the serial case workers map one-to-one onto
// cores — so this *is* the CPU budget. (In the threaded case no worker
// count leaves headroom: one conversion already saturates the machine.
// Bounding that needs the OS — `nice`, or the container's own cpu limit.)
//
// Capped at 8 because past there the limit stops being CPU: every worker
// holds a full-resolution develop, ~54 MB of TIFF for an 18 MP frame plus
// the encoder's buffers, and the throughput wins have flattened anyway.
//
// A machine that wants otherwise says so: `--convert-workers` /
// `$TIDECOMB_CONVERT_WORKERS`.
func DefaultConvertWorkers() int {
	return max(1, min(runtime.NumCPU()/2, 8))
}

// convertWorkers is the effective worker count for this server.
func (s *Server) convertWorkerCount() int {
	if s.convertWorkers > 0 {
		return s.convertWorkers
	}
	return DefaultConvertWorkers()
}

// runConvert performs the pass, recording progress as it goes. It never
// aborts on a single bad file: a batch of RAW files from a real camera roll
// will contain something the decoder chokes on, and losing the remaining
// 400 conversions to it would be absurd.
//
// Outcomes are collected per item and assembled in order afterwards, so the
// report reads the same however the work was scheduled.
func (s *Server) runConvert(ctx context.Context, items []convertItem, byID map[string]db.File,
	libs map[string]*config.Library, format photoconvert.Format, quality int) {

	// Exclude upload commits from every library this pass touches: a
	// convert writes its output to a path it chose, with no reservation an
	// in-flight commit would respect, and the commit's own reservation is
	// invisible to it — so without this the two can overwrite each other's
	// file. Acquired in sorted order because this is the one caller that
	// takes more than one; a commit only ever takes its own.
	libIDs := make([]string, 0, len(libs))
	for id := range libs {
		libIDs = append(libIDs, id)
	}
	sort.Strings(libIDs)
	for _, id := range libIDs {
		defer s.ingest.exclusive(id)()
	}

	// outcome is one file's result: exactly one field is set.
	type outcome struct {
		skipped *batchItem
		failed  *batchItem
		ok      bool
	}
	outcomes := make([]outcome, len(items))

	var (
		wg   sync.WaitGroup
		sem  = make(chan struct{}, s.convertWorkerCount())
		mu   sync.Mutex // guards done
		done int
	)

	for i, it := range items {
		if it.Status != convPlanned {
			reason := it.Status
			if it.Reason != "" {
				reason = it.Reason
			}
			outcomes[i] = outcome{skipped: &batchItem{Path: it.Path, Reason: reason}}
			continue
		}
		if err := ctx.Err(); err != nil {
			// Cancelled (job-queue item stage 6), or the server is
			// shutting down — transcribeBatch's own worker loop names the
			// same ambiguity. Everything converted so far is committed —
			// each file is its own transaction — so report only what is
			// left.
			outcomes[i] = outcome{failed: &batchItem{Path: it.Path, Reason: "stopped before this file was reached"}}
			continue
		}
		lib := libs[byID[it.ID].Library]
		if lib == nil {
			outcomes[i] = outcome{failed: &batchItem{Path: it.Path, Reason: "unknown library"}}
			continue
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(i int, it convertItem, lib config.Library) {
			defer wg.Done()
			defer func() { <-sem }()

			_, err := photoconvert.Convert(ctx, s.store, lib, it.Path, photoconvert.Options{
				Format:  format,
				Quality: quality,
			})
			mu.Lock()
			done++
			s.converts.progress(done)
			mu.Unlock()
			if err != nil {
				outcomes[i] = outcome{failed: &batchItem{Path: it.Path, Reason: err.Error()}}
				// Conversion is the only lossy action, and a pass runs
				// unattended — the response that names the failure is long
				// gone by the time anyone looks.
				s.report(ctx, telemetry.Signal{
					Event: telemetry.EventConvertFailed, Library: lib.ID,
					Path: it.Path, Detail: "converting to " + string(format), Err: err,
				})
				return
			}
			outcomes[i] = outcome{ok: true}
		}(i, it, *lib)
	}
	wg.Wait()

	res := &convertResult{Requested: len(items), Skipped: []batchItem{}, Failed: []batchItem{}}
	for _, o := range outcomes {
		switch {
		case o.ok:
			res.Converted++
		case o.skipped != nil:
			res.Skipped = append(res.Skipped, *o.skipped)
		case o.failed != nil:
			res.Failed = append(res.Failed, *o.failed)
		}
	}
	s.converts.finish(res, nil)
}

// buildConvertPlan computes, for each file, what it would convert to and
// whether it can — resolving each library once. It performs no mutation.
// The returned map holds the libraries the plan touches, so the caller can
// hand them to the detached worker without re-resolving them against a
// request context that is about to be cancelled.
func (s *Server) buildConvertPlan(ctx context.Context, id identity, files []db.File,
	format photoconvert.Format) ([]convertItem, map[string]*config.Library) {

	type libState struct {
		lib    *config.Library
		reason string // "" = convertible
	}
	cache := map[string]libState{}
	libs := map[string]*config.Library{}
	resolve := func(libID string) libState {
		if st, ok := cache[libID]; ok {
			return st
		}
		lib, reason := s.libDeletable(ctx, id, libID)
		st := libState{lib: lib, reason: reason}
		cache[libID] = st
		if reason == "" {
			libs[libID] = lib
		}
		return st
	}
	// One check for the whole plan: the backend is a property of the
	// server, not of any file, and reporting it per item is what lets the
	// UI explain an empty plan instead of showing zero rows.
	backendOK := photoconvert.Available() && photoconvert.Supports(format)

	items := make([]convertItem, 0, len(files))
	for _, f := range files {
		it := convertItem{ID: f.ID, Path: f.Path, Size: f.Size}
		if !backendOK {
			it.Status = convNoBackend
			items = append(items, it)
			continue
		}
		// Kind, not library type: a mixed library holds videos that this
		// action must leave alone (their conversion is `tidecomb convert`, a
		// stream copy — an entirely different, lossless operation).
		if config.NormalizeType(config.MediaType(f.Type)) != config.MediaTypePhoto {
			it.Status = convNotPhoto
			items = append(items, it)
			continue
		}
		st := resolve(f.Library)
		if st.reason != "" {
			it.Status = st.reason
			items = append(items, it)
			continue
		}
		if format.IsTarget(f.Path) {
			it.Status = convAlreadyTarget
			items = append(items, it)
			continue
		}
		it.To = photoconvert.Target(f.Path, format)
		dst, err := safeJoin(st.lib.Path, it.To)
		if err != nil {
			it.Status = convError
			it.Reason = err.Error()
			items = append(items, it)
			continue
		}
		if _, err := os.Stat(dst); err == nil {
			it.Status = convDestExists
			items = append(items, it)
			continue
		}
		// A source that has already gone is not convertible, and finding
		// out here keeps it out of the tally's failure list.
		if _, err := os.Stat(filepath.Join(st.lib.Path, filepath.FromSlash(f.Path))); errors.Is(err, os.ErrNotExist) {
			it.Status = convError
			it.Reason = "file is missing on disk"
			items = append(items, it)
			continue
		}
		it.Status = convPlanned
		items = append(items, it)
	}
	return items, libs
}
