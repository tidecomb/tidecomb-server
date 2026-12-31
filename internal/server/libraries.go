// Library management API: admin-only CRUD over library definitions
// (id, name, path, type, structure, columns). Library definitions live
// in the SQLite store; there is no config file. Handlers are wired in New
// under adminOnly.
package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// scanJobs is the metadata-extraction concurrency for a dashboard-driven
// scan (matches the CLI default).
const scanJobs = 8

// handleLibraryCreate adds a new library. The id is caller-supplied; the
// path must be an existing directory.
func (s *Server) handleLibraryCreate(w http.ResponseWriter, r *http.Request) {
	// HoverPreview defaults true so a caller that omits it (or a client
	// built before this field existed) gets the on-by-default behavior the
	// decision calls for; a video/mixed library's create form sends it
	// explicitly either way, and the resolver forces it off for photo/audio
	// regardless of what lands here.
	// The chapter thumbnail settings default the same way.
	lib := config.Library{
		HoverPreview:           true,
		ChapterThumbnails:      true,
		ChapterThumbnailOffset: config.DefaultChapterThumbnailOffset,
	}
	if err := json.NewDecoder(r.Body).Decode(&lib); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := config.ValidateLibrary(&lib); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := config.CheckPathExists(lib.Path); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.store.CreateLibrary(r.Context(), &lib); err != nil {
		if db.IsUniqueViolation(err) {
			jsonError(w, http.StatusConflict, "a library with this id already exists")
			return
		}
		s.internalError(w, err)
		return
	}
	writeJSON(w, libraryForClient(lib))
}

// libraryForClient is lib as an API response reports it. chapter_thumbnails
// is the resolved value: no route enforces that setting, so a client has to
// be able to act on it as sent. The stored flag is left alone.
func libraryForClient(lib config.Library) config.Library {
	lib.ChapterThumbnails = lib.ChapterThumbnailsEnabled()
	return lib
}

// handleLibraryUpdate edits an existing library. Only the fields present
// in the body change; the id is immutable.
func (s *Server) handleLibraryUpdate(w http.ResponseWriter, r *http.Request) {
	lib, err := s.library(r.Context(), r.PathValue("id"))
	if err != nil {
		jsonError(w, http.StatusNotFound, "library not found")
		return
	}
	var body struct {
		Name      *string           `json:"name"`
		Path      *string           `json:"path"`
		Type      *config.MediaType `json:"type"`
		Structure *string           `json:"structure"`
		// Where an upload lands. Empty upload_placement means "structure",
		// empty inbox_path means the built-in default, following the same
		// clear-an-override-by-sending-"" convention as the schedules below.
		UploadPlacement *string   `json:"upload_placement"`
		InboxPath       *string   `json:"inbox_path"`
		Columns         *[]string `json:"columns"`
		DefaultView     *string   `json:"default_view"`
		DefaultSort     *string   `json:"default_sort"`
		DefaultSortDir  *string   `json:"default_sort_dir"`
		ConvertQual     *string   `json:"convert_quality"`
		Diagnostics     *string   `json:"diagnostics"`
		UsageStats      *string   `json:"usage_stats"`
		FolderBrowsing  *string   `json:"folder_browsing"`
		BackfillDate    *string   `json:"backfill_date"`
		// Schedule config. Empty/zero means "use the built-in default",
		// so a client clears an override by sending "" or 0 rather than
		// having to know what the default currently is.
		ScanSchedule  *string `json:"scan_schedule"`
		LogSchedule   *string `json:"log_schedule"`
		LogMaxAge     *int    `json:"log_max_age"`
		LogMaxEntries *int    `json:"log_max_entries"`
		// ThumbTime overrides the default video-thumbnail seek offset
		// (seconds) for this library. 0 clears it back to the built-in
		// default, following the same convention as the schedule fields
		// above.
		ThumbTime *float64 `json:"thumb_time"`
		// EmbedDefaultThumbnail opts this library into writing a video's
		// default thumbnail frame into the file itself (as a real embedded
		// cover) during a scan, for videos that have no cover at all. Off
		// by default; see internal/thumbembed.
		EmbedDefaultThumbnail *bool `json:"embed_default_thumbnail"`
		// HoverPreview turns the grid hover-preview slideshow on or off for
		// this library. HoverPreviewFrames/Width/IntervalMS follow the same
		// 0-clears-to-built-in convention as the schedule fields above.
		HoverPreview           *bool `json:"hover_preview"`
		HoverPreviewFrames     *int  `json:"hover_preview_frames"`
		HoverPreviewWidth      *int  `json:"hover_preview_width"`
		HoverPreviewIntervalMS *int  `json:"hover_preview_interval_ms"`
		// ChapterThumbnailOffset is in whole seconds, and 0 is a real value
		// (the chapter's first frame): sending it clears nothing.
		ChapterThumbnails      *bool `json:"chapter_thumbnails"`
		ChapterThumbnailOffset *int  `json:"chapter_thumbnail_offset"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Name != nil {
		lib.Name = *body.Name
	}
	if body.Path != nil {
		lib.Path = *body.Path
	}
	if body.Type != nil {
		lib.Type = *body.Type
	}
	if body.Structure != nil {
		lib.Structure = *body.Structure
	}
	if body.UploadPlacement != nil {
		lib.UploadPlacement = *body.UploadPlacement
	}
	if body.InboxPath != nil {
		lib.InboxPath = *body.InboxPath
	}
	if body.Columns != nil {
		lib.Columns = *body.Columns
	}
	if body.DefaultView != nil {
		lib.DefaultView = *body.DefaultView
	}
	if body.DefaultSort != nil {
		lib.DefaultSort = *body.DefaultSort
	}
	if body.DefaultSortDir != nil {
		lib.DefaultSortDir = *body.DefaultSortDir
	}
	if body.ConvertQual != nil {
		lib.ConvertQuality = *body.ConvertQual
	}
	if body.Diagnostics != nil {
		lib.Diagnostics = *body.Diagnostics
	}
	if body.UsageStats != nil {
		lib.UsageStats = *body.UsageStats
	}
	if body.FolderBrowsing != nil {
		lib.FolderBrowsing = *body.FolderBrowsing
	}
	if body.BackfillDate != nil {
		lib.BackfillDate = *body.BackfillDate
	}
	if body.ScanSchedule != nil {
		lib.ScanSchedule = *body.ScanSchedule
	}
	if body.LogSchedule != nil {
		lib.LogSchedule = *body.LogSchedule
	}
	if body.LogMaxAge != nil {
		lib.LogMaxAge = *body.LogMaxAge
	}
	if body.LogMaxEntries != nil {
		lib.LogMaxEntries = *body.LogMaxEntries
	}
	if body.ThumbTime != nil {
		lib.ThumbTime = *body.ThumbTime
	}
	if body.EmbedDefaultThumbnail != nil {
		lib.EmbedDefaultThumbnail = *body.EmbedDefaultThumbnail
	}
	if body.HoverPreview != nil {
		lib.HoverPreview = *body.HoverPreview
	}
	if body.HoverPreviewFrames != nil {
		lib.HoverPreviewFrames = *body.HoverPreviewFrames
	}
	if body.HoverPreviewWidth != nil {
		lib.HoverPreviewWidth = *body.HoverPreviewWidth
	}
	if body.HoverPreviewIntervalMS != nil {
		lib.HoverPreviewIntervalMS = *body.HoverPreviewIntervalMS
	}
	if body.ChapterThumbnails != nil {
		lib.ChapterThumbnails = *body.ChapterThumbnails
	}
	if body.ChapterThumbnailOffset != nil {
		lib.ChapterThumbnailOffset = *body.ChapterThumbnailOffset
	}
	if err := config.ValidateLibrary(lib); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Unlike create, an update does not require the path to exist: an
	// offline (unmounted) library is a normal state, and an admin must be
	// able to edit its config — repoint a moved path, adjust columns, or
	// rename — while it is offline. A missing path surfaces as the
	// library's "offline" status, not an error. ValidateLibrary still
	// enforces an absolute path.
	if err := s.store.SaveLibrary(r.Context(), lib); err != nil {
		s.internalError(w, err)
		return
	}
	// "Off" has to mean "no history", the same as it does for diagnostics —
	// otherwise switching it off leaves behind exactly the record the user was
	// declining to keep.
	if !lib.RecordsUsage() {
		if err := s.store.ClearDailyActivity(r.Context(), lib.ID); err != nil {
			slog.Error("clearing usage history", "library", lib.ID, "err", err)
		}
	}
	writeJSON(w, libraryForClient(*lib))
}

// scanResult is the dashboard summary of a library scan (file sync +
// metadata extraction), mirroring the CLI's per-library output.
type scanResult struct {
	Found       int   `json:"found"`
	Added       int   `json:"added"`
	Updated     int   `json:"updated"`
	Moved       int   `json:"moved"`
	Unchanged   int   `json:"unchanged"`
	Purged      int   `json:"purged"`
	TotalSize   int64 `json:"total_size"`
	MetaPending int   `json:"meta_pending"`
	MetaUpdated int   `json:"meta_updated"`
	MetaFailed  int   `json:"meta_failed"`
	// MetaIncomplete counts files found to be truncated. Its own field
	// rather than part of MetaFailed: an incomplete file extracts
	// successfully, so it would never reach that counter, and the summary
	// line would stay silent about the one thing the check exists to find.
	MetaIncomplete int `json:"meta_incomplete"`
	// MetaBackfillFailed counts files where backfill_date_from_mtime tried
	// to write a date tag and the write itself failed — same reasoning as
	// MetaIncomplete: the file otherwise extracted fine, so folding this
	// into MetaFailed would misreport it as an unreadable file.
	MetaBackfillFailed int `json:"meta_backfill_failed"`
	// MetaThumbnailEmbedFailed is the same shape of counter for
	// embed_default_thumbnail: a video had no cover, the library opted
	// in, and the write itself failed.
	MetaThumbnailEmbedFailed int `json:"meta_thumbnail_embed_failed"`
}

// scanRequest is the POST body selecting which scan tier to run. An absent
// or empty mode is the default (stat-witness) tier.
type scanRequest struct {
	Mode string `json:"mode"` // "pending" | "verify" | "all"
}

// handleLibraryScan starts a background scan of one library and returns its
// initial status with 202. Gated by write access to the library rather than
// global admin, so per-library admins can scan their own libraries.
//
// The scan runs detached (see scanjob.go): a full metadata rebuild takes
// many minutes, and running it inline meant the client's disconnect
// cancelled it. Progress is polled via handleLibraryScanStatus.
func (s *Server) handleLibraryScan(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	lib, err := s.library(r.Context(), id)
	if err != nil {
		jsonError(w, http.StatusNotFound, "library not found")
		return
	}
	if !caller(r).canWrite(id) {
		jsonError(w, http.StatusForbidden, "write access required")
		return
	}

	// An empty body is allowed and means the default tier.
	var req scanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	mode, err := scan.ParseSelectMode(req.Mode)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Fail fast on an offline library rather than starting a job that can
	// only end in ErrNotMounted.
	if !mounted(lib.Path) {
		jsonError(w, http.StatusConflict, "library path is not mounted")
		return
	}

	if msg := s.scanBlocker(id); msg != "" {
		jsonError(w, http.StatusConflict, msg)
		return
	}

	job, started := s.scans.begin(id, mode, actorOf(caller(r)))
	if !started {
		jsonError(w, http.StatusConflict, "a scan is already queued or running for this library")
		return
	}
	// The server-lifetime context, not the request's: a client that
	// navigates away must not cancel a multi-minute rebuild, but shutdown
	// must. The error is already recorded on the job the client polls.
	go func() { _ = s.run(s.ctx, *lib, mode) }()

	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, job)
}

// scanBlocker names the job that makes it unsafe to walk library id right
// now, or returns "" when a scan may start. Shared by handleLibraryScan
// (which answers 409 with the message) and the scan-all worker
// (scanalljob.go, which skips the library with it as the reason), so the
// two cannot disagree about what a scan has to wait for.
func (s *Server) scanBlocker(id string) string {
	// A conversion is rewriting files in this library right now. Walking it
	// mid-pass would index a converted file as new before the pass moves
	// the original's record onto it — destroying the record id, and with it
	// every collection membership keyed by that id. See convertjob.go.
	if s.converts.runningFor(id) {
		return "a photo conversion is running in this library — wait for it to finish"
	}

	// The other half of the scan/transcribe interlock (handleTranscribe
	// holds the first). A transcript rewrites a file and re-states its
	// record; a walk that catches the half-old, half-new state can purge
	// and re-add the record, losing its id — the same failure the
	// conversion guard above prevents, for the same reason.
	if s.transcribes.runningIn(id) {
		return "a transcription is running in this library — wait for it to finish"
	}
	// Same reasoning again for the batch queue (transcribebatchjob.go),
	// which rewrites files in exactly the same way, just serially over a
	// selection rather than one file at a time.
	if s.transcribeBatch.runningFor(id) {
		return "a transcription batch is running in this library — wait for it to finish"
	}
	// Same reasoning again for applying an encoding profile
	// (encodeapplyjob.go, video cutter item stage 5): it retires and
	// replaces files in place, exactly the same hazard a walk mid-pass has
	// against the guards above.
	if s.encodeApply.runningFor(id) {
		return "an encoding profile is being applied in this library — wait for it to finish"
	}
	// Same reasoning again for a video cut / smart cut (cutjob.go, job-queue
	// item stage 7): it retires and replaces a file in place exactly like
	// the guards above, and became worth checking here specifically because
	// stage 7 detached it — synchronous under its own request, the race
	// window was at most one HTTP round trip; now it can run for as long as
	// a re-encode does.
	if s.cuts.runningIn(id) {
		return "a video is being cut in this library — wait for it to finish"
	}
	return ""
}

// handleLibraryScanStatus reports the current or most recent scan of one
// library, for the dashboard's progress polling. Read access is enough —
// seeing that a scan is running is not a write.
//
// A library that has never been scanned in this process returns an idle
// job with no result rather than 404: "nothing is running" is the useful
// answer, and the client would have to special-case a 404 to get it.
func (s *Server) handleLibraryScanStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.library(r.Context(), id); err != nil {
		jsonError(w, http.StatusNotFound, "library not found")
		return
	}
	if !caller(r).canRead(id) {
		jsonError(w, http.StatusForbidden, "access required")
		return
	}
	job, ok := s.scans.status(id)
	if !ok {
		job = scanJob{Library: id, State: scanStateIdle}
	}
	writeJSON(w, job)
}

// libraryEvent is one diagnostics row as the dashboard sees it.
type libraryEvent struct {
	ID     int64  `json:"id"`
	TS     int64  `json:"ts"` // unix seconds
	Level  string `json:"level"`
	Event  string `json:"event"`
	FileID string `json:"file_id,omitempty"`
	Path   string `json:"path,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// libraryEventsResponse pages a library's diagnostics. Counts are over the
// whole history, not the page, so the UI can say "16 problems" without
// fetching them all.
type libraryEventsResponse struct {
	Events  []libraryEvent `json:"events"`
	Counts  map[string]int `json:"counts"`
	HasMore bool           `json:"has_more"`
}

// handleLibraryEvents lists a library's recorded scan problems.
//
// Gated on canWrite, not canRead: these are operational details for whoever
// maintains the library — a plain viewer has no way to act on a file that
// failed to extract, and the rows carry tool error text about paths the
// viewer may not otherwise browse.
func (s *Server) handleLibraryEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.library(r.Context(), id); err != nil {
		jsonError(w, http.StatusNotFound, "library not found")
		return
	}
	if !caller(r).canWrite(id) {
		jsonError(w, http.StatusForbidden, "library admin access required")
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 500)
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	// Fetch one extra to know whether another page exists, without a
	// second count query.
	events, err := s.store.ListEvents(r.Context(), id, db.EventFilter{
		Level:  q.Get("level"),
		Event:  q.Get("event"),
		Limit:  limit + 1,
		Before: before,
	})
	if err != nil {
		s.internalError(w, err)
		return
	}
	resp := libraryEventsResponse{Events: []libraryEvent{}}
	if len(events) > limit {
		resp.HasMore = true
		events = events[:limit]
	}
	for _, e := range events {
		resp.Events = append(resp.Events, libraryEvent{
			ID: e.ID, TS: e.TS, Level: e.Level, Event: e.Event,
			FileID: e.FileID, Path: e.Path, Detail: e.Detail,
		})
	}
	counts, err := s.store.CountEvents(r.Context(), id)
	if err != nil {
		s.internalError(w, err)
		return
	}
	resp.Counts = counts
	writeJSON(w, resp)
}

// handleLibraryEventsClear discards a library's diagnostics history.
func (s *Server) handleLibraryEventsClear(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.library(r.Context(), id); err != nil {
		jsonError(w, http.StatusNotFound, "library not found")
		return
	}
	if !caller(r).canWrite(id) {
		jsonError(w, http.StatusForbidden, "library admin access required")
		return
	}
	if err := s.store.ClearEvents(r.Context(), id); err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// damagedLimit caps how many files the damaged-files overview returns. The
// total is always reported, so a larger set still says how large it is.
const damagedLimit = 500

// damagedFinding is one finding on a damaged file.
type damagedFinding struct {
	Event  string `json:"event"`
	Level  string `json:"level"`
	TS     int64  `json:"ts"` // unix seconds, when the finding was recorded
	Detail string `json:"detail,omitempty"`
}

// damagedItem is one damaged file and what was found wrong with it.
type damagedItem struct {
	Library     string           `json:"library"`
	LibraryName string           `json:"library_name"`
	Offline     bool             `json:"offline"`
	FileID      string           `json:"file_id"`
	Path        string           `json:"path"`
	Findings    []damagedFinding `json:"findings"`
}

// libraryRef names a library in the overview's not_recorded list.
type libraryRef struct {
	Library     string `json:"library"`
	LibraryName string `json:"library_name"`
}

// damagedResponse is the cross-library damaged-files overview.
type damagedResponse struct {
	Files       int           `json:"files"`
	Truncated   bool          `json:"truncated"`
	Items       []damagedItem `json:"items"`
	NotRecorded []libraryRef  `json:"not_recorded"`
}

// handleDamagedFiles lists, across every library the caller administers, the
// files a scan found damaged: the findings Repair file fixes
// (db.DamagedEvents), one item per file (TC-0231). It is the per-library
// diagnostics list narrowed to damage and merged, so it takes the same gate,
// canWrite, applied per library; a caller who administers none gets an empty
// overview, not a 403, since there is nothing of theirs to refuse.
//
// A library with diagnostics off records nothing and so cannot be said to be
// clean: it is named in not_recorded instead. An offline library is
// included, since its findings are rows and its records still open; Repair
// refuses there on its own terms.
func (s *Server) handleDamagedFiles(w http.ResponseWriter, r *http.Request) {
	libs, err := s.store.ListLibraries(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	id := caller(r)
	resp := damagedResponse{Items: []damagedItem{}, NotRecorded: []libraryRef{}}
	var ids []string
	names := map[string]string{}
	offline := map[string]bool{}
	for _, lib := range libs {
		if !id.canWrite(lib.ID) {
			continue
		}
		if !lib.RecordsDiagnostics() {
			resp.NotRecorded = append(resp.NotRecorded, libraryRef{Library: lib.ID, LibraryName: lib.Name})
			continue
		}
		ids = append(ids, lib.ID)
		names[lib.ID] = lib.Name
		offline[lib.ID] = !mounted(lib.Path)
	}
	files, total, err := s.store.ListDamaged(r.Context(), ids, damagedLimit)
	if err != nil {
		s.internalError(w, err)
		return
	}
	resp.Files = total
	resp.Truncated = total > len(files)
	for _, f := range files {
		item := damagedItem{
			Library: f.Library, LibraryName: names[f.Library], Offline: offline[f.Library],
			FileID: f.FileID, Path: f.Path, Findings: make([]damagedFinding, 0, len(f.Findings)),
		}
		for _, e := range f.Findings {
			item.Findings = append(item.Findings, damagedFinding{
				Event: e.Event, Level: e.Level, TS: e.TS, Detail: e.Detail,
			})
		}
		resp.Items = append(resp.Items, item)
	}
	writeJSON(w, resp)
}

// handleLibraryDelete removes a library and its indexed files.
func (s *Server) handleLibraryDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.library(r.Context(), id); err != nil {
		jsonError(w, http.StatusNotFound, "library not found")
		return
	}
	// Now that scans are detached, a delete can race one: the scan would
	// keep writing rows for a library that no longer exists. Refuse rather
	// than resurrect it.
	if s.scans.running(id) {
		jsonError(w, http.StatusConflict, "a scan is queued or running for this library")
		return
	}
	// Measuring loudness writes only to rows that exist, so it is stopped
	// rather than being a reason to refuse.
	s.loudness.forget(id)
	if err := s.store.DeleteLibrary(r.Context(), id); err != nil {
		s.internalError(w, err)
		return
	}
	// The third thing a delete has to purge by hand, after library_events and
	// job_runs: in-process counters would otherwise report a deleted library's
	// series for the life of the process.
	s.metrics.ForgetLibrary(id)
	writeJSON(w, map[string]bool{"ok": true})
}

// scanAllRequest is POST /api/libraries/scan's body: the tier, and which
// libraries to scan in what order. No libraries means every library the
// caller can write, in listing order.
type scanAllRequest struct {
	Mode      string   `json:"mode"`
	Libraries []string `json:"libraries"`
}

// handleScanAll starts a scan of several libraries, one after another, as a
// single background job (scanalljob.go), and returns it with 202.
//
// Every library named must exist (404) and be writable by the caller (403)
// — the same gate a single Scan has, applied to each. An offline or busy
// library is accepted and reported as skipped when the run reaches it:
// whether it is mounted then is what matters, not now, and a client with a
// slightly stale list should not have the whole run refused.
func (s *Server) handleScanAll(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := caller(r)
	var req scanAllRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	mode, err := scan.ParseSelectMode(req.Mode)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}

	var libs []string
	if len(req.Libraries) == 0 {
		all, err := s.store.ListLibraries(ctx)
		if err != nil {
			jsonError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for _, l := range all {
			if id.canWrite(l.ID) {
				libs = append(libs, l.ID)
			}
		}
	} else {
		seen := map[string]bool{}
		for _, libID := range req.Libraries {
			if seen[libID] {
				continue
			}
			seen[libID] = true
			if _, err := s.library(ctx, libID); err != nil || !id.canRead(libID) {
				jsonError(w, http.StatusNotFound, "library not found")
				return
			}
			if !id.canWrite(libID) {
				jsonError(w, http.StatusForbidden, "write access required")
				return
			}
			libs = append(libs, libID)
		}
	}
	if len(libs) == 0 {
		jsonError(w, http.StatusBadRequest, "no libraries to scan")
		return
	}

	by := actorOf(id)
	job, started := s.scanAll.begin(mode, libs, by)
	if !started {
		jsonError(w, http.StatusConflict, "a scan of all libraries is already running")
		return
	}
	// The server-lifetime context, as for a single scan: leaving the page
	// must not stop the run, shutdown must.
	go s.runScanAll(s.ctx, mode, libs, by)

	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, job)
}

// handleScanAllStatus reports the current or most recent scan-all, with the
// current library's own live scan status folded in. A run the caller could
// not see on the Job Queue (it includes a library they cannot read) reads
// as idle here, the same no-existence-leak rule; so does no run at all.
func (s *Server) handleScanAllStatus(w http.ResponseWriter, r *http.Request) {
	job, ok := s.scanAll.status()
	if !ok || !canSeeJob(caller(r), job.Libraries) {
		writeJSON(w, scanAllJob{State: scanStateIdle, Outcomes: []scanAllOutcome{}})
		return
	}
	if job.Current != "" {
		if j, ok := s.scans.status(job.Current); ok && j.State == scanStateRunning {
			job.Scan = &j
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, job)
}
