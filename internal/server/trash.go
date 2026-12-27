package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// Trash management: what is in a library's trash, putting files back, and
// destroying them.
//
// A trashed file has no index row — the delete that put it there purged the
// record, its collection membership and its diagnostics. Putting it back
// therefore makes a new record from the file itself; see TC-0020. Deleting
// from the trash is permanent.

// trashPageDefault/Max bound the listing the way the events endpoint bounds
// its history. The totals are unaffected by either: a client reports the
// space in use from Count/Bytes without fetching every entry.
const (
	trashPageDefault = 500
	trashPageMax     = 2000
)

type trashDeleteResp struct {
	Requested int         `json:"requested"`
	Deleted   int         `json:"deleted"`
	Bytes     int64       `json:"bytes"` // freed
	Failed    []batchItem `json:"failed"`
}

type trashEmptyResp struct {
	OK      bool  `json:"ok"`
	Deleted int   `json:"deleted"`
	Bytes   int64 `json:"bytes"`
}

// trashLibrary resolves the library for a trash request and applies the
// gates every one of them shares, writing the response on refusal. mutating
// additionally requires a writable mount.
//
// Access is canWrite, not canRead — the same argument as diagnostics, only
// stronger: these are destructive operations over paths a viewer may not
// otherwise browse.
//
// Offline blocks the destructive endpoints for the reason handleFileDelete
// spells out: on an unmounted library os.Remove returns "no such file",
// which is indistinguishable from "already gone", so an empty would report
// success for a drive that is merely disconnected. Listing is refused too,
// because an unreachable trash reads as an empty one.
func (s *Server) trashLibrary(w http.ResponseWriter, r *http.Request, mutating bool) *config.Library {
	id := r.PathValue("id")
	lib, err := s.library(r.Context(), id)
	if err != nil {
		jsonError(w, http.StatusNotFound, "library not found")
		return nil
	}
	if !caller(r).canWrite(id) {
		jsonError(w, http.StatusForbidden, "library admin access required")
		return nil
	}
	if err := config.CheckPathExists(lib.Path); err != nil {
		jsonError(w, http.StatusConflict, "library is offline: mount it to manage the trash")
		return nil
	}
	if mutating && !pathWritable(lib.Path) {
		jsonError(w, http.StatusConflict,
			"library is not writable by the server: mount it read-write to change the trash")
		return nil
	}
	return lib
}

// recordTrash refreshes a library's cached trash size after the server has
// moved bytes into or out of its trash.
//
// The cache (trash_bytes/trash_files) used to be measured only by a scan, so
// after a delete the Libraries page's Trash section reported the trash as it
// stood at the last scan — "empty" for a library first deleted from since,
// with no way to open the list. Re-walking the trash is cheap next to the
// delete that prompted it: it is the trash, not the library.
//
// A failure is logged, never returned: the files have already moved, and the
// stale figure keeps its old timestamp and reads as stale.
func (s *Server) recordTrash(ctx context.Context, lib *config.Library) {
	listing, err := trash.List(lib.Path, 0)
	if err != nil {
		slog.Error("measuring trash", "library", lib.ID, "err", err)
		return
	}
	s.storeTrashStats(ctx, lib.ID, listing)
}

// storeTrashStats writes a listing's totals as the library's cached trash
// size. Count and Bytes are over the whole trash even when Entries is
// capped, so any listing will do.
func (s *Server) storeTrashStats(ctx context.Context, libID string, l trash.Listing) {
	// Detached from the request: a client that hangs up after its delete
	// must not leave the cache describing the trash before it.
	ctx = context.WithoutCancel(ctx)
	if err := s.store.UpdateTrashStats(ctx, libID,
		l.Bytes, int64(l.Count), time.Now().Unix()); err != nil {
		slog.Error("recording trash stats", "library", libID, "err", err)
	}
}

// handleTrashList reports what a library's trash holds.
func (s *Server) handleTrashList(w http.ResponseWriter, r *http.Request) {
	lib := s.trashLibrary(w, r, false)
	if lib == nil {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = trashPageDefault
	}
	limit = min(limit, trashPageMax)

	listing, err := trash.List(lib.Path, limit)
	if err != nil {
		s.internalError(w, err)
		return
	}
	// The walk just measured the whole trash, so keep the cache honest for
	// free — this also corrects it after work that retires files outside
	// these handlers (convert, cut, repair) the moment anyone looks.
	s.storeTrashStats(r.Context(), lib.ID, listing)
	writeJSON(w, listing)
}

// handleTrashDelete destroys the named trashed files.
//
// Selection is by trash-relative path rather than the selector envelope the
// other bulk endpoints take: that resolves ids against the files table, and
// the trash has no rows there. Each path is validated against the trash root
// before anything is touched.
//
// It follows the batch convention — 200 with a per-file tally — so one bad
// path does not abandon the rest of a cull.
func (s *Server) handleTrashDelete(w http.ResponseWriter, r *http.Request) {
	lib := s.trashLibrary(w, r, true)
	if lib == nil {
		return
	}
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if len(req.Paths) == 0 {
		jsonError(w, http.StatusBadRequest, "no paths given")
		return
	}
	if len(req.Paths) > maxBatch {
		jsonError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("selection too large (over %d files) — empty the trash instead", maxBatch))
		return
	}

	res := trashDeleteResp{Requested: len(req.Paths), Failed: []batchItem{}}
	for _, p := range req.Paths {
		n, err := trash.Remove(lib.Path, p)
		if err != nil {
			res.Failed = append(res.Failed, batchItem{Path: p, Reason: err.Error()})
			continue
		}
		res.Deleted++
		res.Bytes += n
	}
	if res.Deleted > 0 {
		s.recordTrash(r.Context(), lib)
	}
	writeJSON(w, res)
}

type trashRestoreItem struct {
	Path         string `json:"path"`              // trash-relative, as requested
	RestoredPath string `json:"restored_path"`     // library-relative
	Warning      string `json:"warning,omitempty"` // restored, but not indexed
}

type trashRestoreResp struct {
	Requested int                `json:"requested"`
	Restored  []trashRestoreItem `json:"restored"`
	Failed    []batchItem        `json:"failed"`
}

// handleTrashRestore moves the named trashed files back into the library and
// indexes them. Selection and the batch convention are handleTrashDelete's.
func (s *Server) handleTrashRestore(w http.ResponseWriter, r *http.Request) {
	lib := s.trashLibrary(w, r, true)
	if lib == nil {
		return
	}
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if len(req.Paths) == 0 {
		jsonError(w, http.StatusBadRequest, "no paths given")
		return
	}
	if len(req.Paths) > maxBatch {
		jsonError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("selection too large (over %d files)", maxBatch))
		return
	}

	// The same gate an upload commit takes: a scan walk or a conversion must
	// not run while files are appearing in the library.
	release, ok := s.ingest.commit(r.Context(), lib.ID, ingestCommitWait)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(ingestCommitWait.Seconds())))
		jsonError(w, http.StatusConflict, "a scan or conversion is running in this library — try again when it finishes")
		return
	}
	defer release()

	// Detached from the request: a client that hangs up must not leave a
	// file moved back but not indexed.
	ctx := context.WithoutCancel(r.Context())
	res := trashRestoreResp{Requested: len(req.Paths), Restored: []trashRestoreItem{}, Failed: []batchItem{}}
	for _, p := range req.Paths {
		rel, err := trash.Restore(lib.Path, p)
		if err != nil {
			res.Failed = append(res.Failed, batchItem{Path: p, Reason: err.Error()})
			continue
		}
		item := trashRestoreItem{Path: p, RestoredPath: rel}
		if err := s.indexRestored(ctx, lib, rel); err != nil {
			slog.Warn("indexing a restored file", "library", lib.ID, "path", rel, "err", err)
			item.Warning = "put back, but not indexed yet (run a scan): " + err.Error()
		}
		res.Restored = append(res.Restored, item)
	}
	if len(res.Restored) > 0 {
		s.recordTrash(ctx, lib)
	}
	writeJSON(w, res)
}

// indexRestored records a file just put back, reading its metadata without
// writing any: ExtractInto does no date backfill, tag normalize or thumbnail
// embed, and the witness stamped here keeps the next scan from treating the
// file as new and doing them. A file type the library does not index is left
// alone.
func (s *Server) indexRestored(ctx context.Context, lib *config.Library, rel string) error {
	if _, ok := scan.KindForExt(rel); !ok {
		return nil
	}
	doc, err := scan.ExtractInto(ctx, *lib, rel, scan.ExtractOptions{})
	if err != nil {
		return err
	}
	doc.ID = db.NewID()
	doc.LastSeen = time.Now().UnixNano()
	return s.store.PutFile(ctx, doc)
}

// handleTrashEmpty destroys everything in a library's trash.
func (s *Server) handleTrashEmpty(w http.ResponseWriter, r *http.Request) {
	lib := s.trashLibrary(w, r, true)
	if lib == nil {
		return
	}
	held, err := trash.Empty(lib.Path)
	// Measure even after a failure: a partial empty still freed something.
	s.recordTrash(r.Context(), lib)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, trashEmptyResp{OK: true, Deleted: held.Count, Bytes: held.Bytes})
}
