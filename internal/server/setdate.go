package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/dateset"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// set-date item statuses. "planned" is the only one the apply step acts
// on; the rest explain why a file keeps its current date. "blocked"
// carries the libEditable reason (no access, offline, read-only, …).
const (
	setDatePlanned   = "planned"
	setDateUnchanged = "unchanged" // current date already equals the mtime date
	setDateBlocked   = "blocked"   // library/kind cannot be written (see reason)
)

// setDateItem is the plan (and preview) for one file: where it is, its
// current date tag, the date its mtime maps to, and whether it can be set.
type setDateItem struct {
	ID      string `json:"id"`
	Path    string `json:"path"`              // path relative to the library
	Current string `json:"current,omitempty"` // existing date tag, for display
	Next    string `json:"next"`              // date derived from the file's mtime
	Status  string `json:"status"`            // one of the setDate* constants
	Reason  string `json:"reason,omitempty"`  // detail when blocked
}

type setDateSummaryResp struct {
	Count   int           `json:"count"`   // files in the (capped) selection
	Planned int           `json:"planned"` // how many would actually change
	Capped  bool          `json:"capped"`  // selection exceeded maxBatch
	Items   []setDateItem `json:"items"`
}

type setDateResult struct {
	Requested int         `json:"requested"`
	Updated   int         `json:"updated"`
	Skipped   []batchItem `json:"skipped"`
	Failed    []batchItem `json:"failed"`
}

// handleSetDateSummary previews the date each selected file would get from
// its own modification time, without touching the filesystem.
func (s *Server) handleSetDateSummary(w http.ResponseWriter, r *http.Request) {
	files, capped, code, msg := s.resolveOrganize(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	items := s.buildSetDatePlan(r.Context(), caller(r), files)
	planned := 0
	for _, it := range items {
		if it.Status == setDatePlanned {
			planned++
		}
	}
	writeJSON(w, setDateSummaryResp{
		Count:   len(files),
		Planned: planned,
		Capped:  capped,
		Items:   items,
	})
}

// handleSetDate writes the mtime-derived date into every "planned" file
// and updates the stored date. Files already carrying that date, or in a
// library that cannot be written, are reported as skipped; per-file write
// failures are reported without aborting the rest.
func (s *Server) handleSetDate(w http.ResponseWriter, r *http.Request) {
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
	items := s.buildSetDatePlan(ctx, id, files)

	// Library paths, resolved once each (buildSetDatePlan already proved
	// them editable, so a lookup miss here is an internal inconsistency).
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

	res := setDateResult{Requested: len(items), Skipped: []batchItem{}, Failed: []batchItem{}}
	byID := make(map[string]db.File, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}
	var patches []db.Patch
	// One lookup for the whole batch: the setting cannot change mid-request,
	// and a per-file query would be a database round trip per write.
	protect := s.protection(r)

	for _, it := range items {
		if it.Status != setDatePlanned {
			reason := it.Status
			if it.Reason != "" {
				reason = it.Reason
			}
			res.Skipped = append(res.Skipped, batchItem{Path: it.Path, Reason: reason})
			continue
		}
		lib := libOf(byID[it.ID].Library)
		if lib == nil {
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: "unknown library"})
			continue
		}
		abs := filepath.Join(lib.Path, filepath.FromSlash(it.Path))
		next := it.Next
		kind := config.NormalizeType(config.MediaType(byID[it.ID].Type))
		werr := s.timeTagWrite(lib.ID, func() (tagwrite.Route, error) {
			return dateset.Apply(kind, abs, next, protect)
		})
		if werr != nil {
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: werr.Error()})
			continue
		}
		// Update the index directly (no re-extract — only the date tag
		// changed) and re-stamp the extraction witness. mtime is left to
		// advance by the write, so this re-stat is what keeps the stored
		// mtime consistent with disk and the file from being left pending.
		// Both witness halves must be stamped or PendingFiles re-queues the
		// file.
		set := map[string]any{"date": next}
		if st, err := os.Stat(abs); err == nil {
			set["mtime"] = st.ModTime().Unix()
			set["size"] = st.Size()
			set["meta_mtime"] = st.ModTime().Unix()
			set["meta_size"] = st.Size()
		}
		// The write rewrote the file, so its stored content signature no
		// longer describes the bytes on disk — refresh it, or a later move
		// of this file would go unrecognized and cost it its record id.
		if sig, err := scan.ContentSignature(abs); err == nil {
			set["csig"] = sig
		}
		patches = append(patches, db.Patch{ID: it.ID, Set: set})
		res.Updated++
	}

	if err := s.store.ApplyPatches(ctx, patches); err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, res)
}

// buildSetDatePlan computes, for each file, the date its mtime maps to and
// whether it can be written there — resolving each library's editability
// once. It performs no mutation.
func (s *Server) buildSetDatePlan(ctx context.Context, id identity, files []db.File) []setDateItem {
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

	items := make([]setDateItem, 0, len(files))
	for _, f := range files {
		it := setDateItem{
			ID:      f.ID,
			Path:    f.Path,
			Current: f.Date,
			Next:    dateset.FromMtime(f.Mtime),
		}
		if st := resolve(f.Library); !st.ok {
			it.Status = setDateBlocked
			it.Reason = st.reason
			items = append(items, it)
			continue
		}
		kind := config.NormalizeType(config.MediaType(f.Type))
		if !editableMediaType(kind) {
			it.Status = setDateBlocked
			it.Reason = "not an editable media type"
			items = append(items, it)
			continue
		}
		if ok, msg := writerAvailable(kind, false); !ok {
			it.Status = setDateBlocked
			it.Reason = msg
			items = append(items, it)
			continue
		}
		// A file that already carries any date keeps it. This used to
		// compare against it.Next (the date the file's *current* mtime
		// would produce), which relied on mtime staying fixed forever once
		// written — true back when writes preserved mtime, false now that
		// they deliberately let it advance (internal/fsattr). Comparing
		// against a moving mtime would silently overwrite an already-set,
		// correct historical date with "today" on a second run.
		if f.Date != "" {
			it.Status = setDateUnchanged
		} else {
			it.Status = setDatePlanned
		}
		items = append(items, it)
	}
	return items
}
