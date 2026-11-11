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
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// Trash management: what is in a library's trash, and destroying it.
//
// Everything here is permanent. A trashed file has no index row — the delete
// that put it there purged the record, its collection membership and its
// diagnostics — so there is nothing to reconcile and nothing to undo.
// Restoring is deliberately absent; see TC-0020.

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
			"library is not writable by the server: mount it read-write to empty the trash")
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
