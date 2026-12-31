package server

// handleRefresh and handleRefreshSummary back the dashboard's "Refresh
// metadata from file" bulk action: a deliberate, user-triggered re-read of
// selected files straight from disk, for exactly the case a scan's own
// witness cannot help with — the file was manually replaced or repaired
// (e.g. restored from a backup after being flagged media_incomplete) with
// its mtime and size preserved, so an ordinary scan would never notice it
// changed and a `--verify` sweep of the whole library is more than the
// situation calls for.
//
// It is a thin dispatcher over the extraction primitives every other write
// path already resyncs through — scan.RefreshPhotos (batched exiftool) for
// photos, scan.RefreshFile (one ffprobe/exiftool call each) for video/audio
// — rather than a new extraction path of its own.

import (
	"context"
	"fmt"
	"net/http"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// refresh item statuses. "planned" is the only one the apply step acts on;
// "blocked" carries the libEditable reason (no access, offline, read-only,
// unsupported kind…), same convention as setDateItem.
const (
	refreshPlanned = "planned"
	refreshBlocked = "blocked"
)

// refreshItem is the plan (and preview) for one file: where it is, and
// whether it can be re-read.
type refreshItem struct {
	ID     string `json:"id"`
	Path   string `json:"path"` // path relative to the library
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type refreshSummaryResp struct {
	Count   int           `json:"count"`   // files in the (capped) selection
	Planned int           `json:"planned"` // how many would actually be re-read
	Capped  bool          `json:"capped"`  // selection exceeded maxBatch
	Items   []refreshItem `json:"items"`
}

type refreshResult struct {
	Requested int         `json:"requested"`
	Updated   int         `json:"updated"`
	Skipped   []batchItem `json:"skipped"`
	Failed    []batchItem `json:"failed"`
}

// handleRefreshSummary previews which selected files would be re-read,
// without touching the filesystem.
func (s *Server) handleRefreshSummary(w http.ResponseWriter, r *http.Request) {
	files, capped, code, msg := s.resolveOrganize(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	items := s.buildRefreshPlan(r.Context(), caller(r), files)
	planned := 0
	for _, it := range items {
		if it.Status == refreshPlanned {
			planned++
		}
	}
	writeJSON(w, refreshSummaryResp{
		Count:   len(files),
		Planned: planned,
		Capped:  capped,
		Items:   items,
	})
}

// handleRefresh re-extracts every "planned" file's metadata from disk.
// Files in a library that cannot be written are reported as skipped;
// per-file read failures are reported without aborting the rest — a
// selection spanning several libraries, or several damaged files, should
// still make progress on everything else.
func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	files, capped, code, msg := s.resolveOrganize(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	if capped {
		jsonError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("selection too large (over %d files) — narrow the filter", maxBatch))
		return
	}
	ctx := r.Context()
	id := caller(r)
	items := s.buildRefreshPlan(ctx, id, files)

	// Library lookups and diagnostics recorders, one of each per library
	// touched — a selection can span several. The recorder is what lets a
	// repaired file's stale media_incomplete finding retract the same way
	// a scan's own verify sweep would (scan.RefreshFile surfaces the same
	// checked/missing verdict extractAV computes internally); it is
	// per-library because that is what newRecorder (and the diagnostics
	// opt-out it reads) is scoped to.
	libs := map[string]*config.Library{}
	libOf := func(libID string) *config.Library {
		if l, ok := libs[libID]; ok {
			return l
		}
		l, err := s.library(ctx, libID)
		if err != nil {
			l = nil
		}
		libs[libID] = l
		return l
	}
	recs := map[string]*recorder{}
	recFor := func(libID string) *recorder {
		if rec, ok := recs[libID]; ok {
			return rec
		}
		var rec *recorder
		if lib := libOf(libID); lib != nil {
			rec = s.newRecorder(ctx, *lib)
		}
		recs[libID] = rec
		return rec
	}

	res := refreshResult{Requested: len(items), Skipped: []batchItem{}, Failed: []batchItem{}}
	byID := make(map[string]db.File, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}

	// Split by file kind, not library type — same reasoning as the scan
	// pipeline: photos batch through one exiftool invocation per up to 48
	// files, video/audio each cost their own ffprobe call.
	photoIDs := map[string][]string{} // library -> ids
	avIDs := map[string][]string{}    // library -> ids
	pathByID := map[string]string{}   // for reporting once results come back
	for _, it := range items {
		if it.Status != refreshPlanned {
			reason := it.Status
			if it.Reason != "" {
				reason = it.Reason
			}
			res.Skipped = append(res.Skipped, batchItem{Path: it.Path, Reason: reason})
			continue
		}
		f := byID[it.ID]
		pathByID[it.ID] = it.Path
		kind := config.NormalizeType(config.MediaType(f.Type))
		if kind == config.MediaTypePhoto {
			photoIDs[f.Library] = append(photoIDs[f.Library], it.ID)
		} else {
			avIDs[f.Library] = append(avIDs[f.Library], it.ID)
		}
	}

	for library, ids := range photoIDs {
		lib := libOf(library)
		if lib == nil {
			for _, fid := range ids {
				res.Failed = append(res.Failed, batchItem{Path: pathByID[fid], Reason: "unknown library"})
			}
			continue
		}
		failed, err := scan.RefreshPhotos(ctx, s.store, *lib, ids)
		if err != nil {
			s.internalError(w, err)
			return
		}
		for _, fid := range ids {
			if rerr, bad := failed[fid]; bad {
				res.Failed = append(res.Failed, batchItem{Path: pathByID[fid], Reason: rerr.Error()})
				continue
			}
			res.Updated++
		}
	}

	for library, ids := range avIDs {
		lib := libOf(library)
		if lib == nil {
			for _, fid := range ids {
				res.Failed = append(res.Failed, batchItem{Path: pathByID[fid], Reason: "unknown library"})
			}
			continue
		}
		for _, fid := range ids {
			checked, missing, rerr := scan.RefreshReplacedFile(ctx, s.store, *lib, fid)
			if rec := recFor(library); rec != nil && checked {
				rec.integrity(scan.Incomplete{ID: fid, Path: pathByID[fid], Missing: missing})
			}
			if rerr != nil {
				res.Failed = append(res.Failed, batchItem{Path: pathByID[fid], Reason: rerr.Error()})
				continue
			}
			res.Updated++
		}
	}

	for _, rec := range recs {
		if rec != nil {
			rec.close()
		}
	}

	writeJSON(w, res)
}

// buildRefreshPlan resolves each file's library once and decides whether it
// can be re-read. It performs no mutation.
func (s *Server) buildRefreshPlan(ctx context.Context, id identity, files []db.File) []refreshItem {
	type libState struct {
		ok     bool
		reason string
	}
	cache := map[string]libState{}
	resolve := func(libID string) libState {
		if st, ok := cache[libID]; ok {
			return st
		}
		ok, reason := s.libEditable(ctx, id, libID)
		st := libState{ok: ok, reason: reason}
		cache[libID] = st
		return st
	}

	items := make([]refreshItem, 0, len(files))
	for _, f := range files {
		it := refreshItem{ID: f.ID, Path: f.Path}
		if st := resolve(f.Library); !st.ok {
			it.Status = refreshBlocked
			it.Reason = st.reason
			items = append(items, it)
			continue
		}
		kind := config.NormalizeType(config.MediaType(f.Type))
		if !editableMediaType(kind) {
			it.Status = refreshBlocked
			it.Reason = "not a refreshable media type"
			items = append(items, it)
			continue
		}
		it.Status = refreshPlanned
		items = append(items, it)
	}
	return items
}
