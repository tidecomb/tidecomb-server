package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/thumbcache"
)

// This file is the video hover-preview item's stage 3: bounding the hover
// frame cache by size, continuously, rather than only by age. hoverpreview.go
// (stage 2) renders and reads frames; this file governs how much of them the
// server is willing to keep.

// seedHoverCacheBytes measures the hover-preview cache's current size at
// startup, the same directory-walk shape Prune already uses for the
// combined thumb_cache_bytes figure, so s.hoverCacheBytes has a correct
// starting point before the first frame of a session ever renders. It then
// runs the same check a write does (maybeEnforceHoverCap), so a cap the
// operator lowered while the server was stopped is enforced immediately on
// the next start rather than waiting for the weekly thumb_evict job.
func (s *Server) seedHoverCacheBytes() {
	if s.thumbDir == "" {
		return
	}
	bytes, _, err := thumbcache.HoverCacheBytes(s.thumbDir)
	if err != nil {
		slog.Error("measuring hover-preview cache at startup", "err", err)
		return
	}
	s.hoverCacheBytes.Store(bytes)
	s.maybeEnforceHoverCap(0)
}

// maybeEnforceHoverCap is called after every hover-frame write (n is the
// size just written; pass 0 to merely re-check, as seedHoverCacheBytes
// does) and is deliberately cheap on the common path — two atomic ops and
// a settings read — so it costs nothing when the cache is nowhere near its
// ceiling. Only once the in-memory counter suggests the cap has been
// crossed does it walk the cache directory at all, and that walk always
// runs in its own goroutine so a hover request is never made to wait on it.
func (s *Server) maybeEnforceHoverCap(n int64) {
	if s.thumbDir == "" {
		return
	}
	total := s.hoverCacheBytes.Add(n)
	max := s.store.HoverCacheMaxBytes(s.ctx)
	if total <= max {
		return
	}
	// CompareAndSwap rather than a mutex: a burst of frames rendered near-
	// simultaneously (one mouse sweep) can all cross the cap together, and
	// only the first of them needs to actually start a sweep — the rest
	// just confirm one is already coming.
	if !s.hoverSweeping.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.hoverSweeping.Store(false)
		_, _, keptBytes, keptFiles, err := thumbcache.EnforceHoverCap(s.thumbDir, max)
		if err != nil {
			slog.Error("enforcing hover-preview cache cap", "err", err)
			return
		}
		s.recordHoverCacheStats(s.ctx, keptBytes, keptFiles)
	}()
}

// recordHoverCacheStats updates the in-memory counter and the persisted
// server-info figures together, so a client that polls GET /api/server-info
// moments after a sweep never sees the two disagree.
func (s *Server) recordHoverCacheStats(ctx context.Context, bytes int64, files int) {
	s.hoverCacheBytes.Store(bytes)
	if err := s.store.SetHoverCacheStats(ctx, bytes, int64(files), time.Now().Unix()); err != nil {
		slog.Error("recording hover-preview cache stats", "err", err)
	}
}

// refreshHoverCacheStats re-measures the hover-preview cache directory from
// scratch and records the result. Used after a Clear action, which changes
// the directory by a caller-supplied amount that maybeEnforceHoverCap's own
// bookkeeping never saw, so re-measuring is simpler and safer than trying
// to subtract it out in memory.
func (s *Server) refreshHoverCacheStats(ctx context.Context) {
	bytes, files, err := thumbcache.HoverCacheBytes(s.thumbDir)
	if err != nil {
		slog.Error("measuring hover-preview cache", "err", err)
		return
	}
	s.recordHoverCacheStats(ctx, bytes, files)
}

// hoverCacheClearResp is the response shape for both clear actions below,
// mirroring trashEmptyResp.
type hoverCacheClearResp struct {
	OK      bool  `json:"ok"`
	Deleted int   `json:"deleted"`
	Bytes   int64 `json:"bytes"`
}

// handleHoverCacheClearGlobal removes every hover-preview cache entry,
// server-wide — Settings > Server's "Clear hover preview cache" action.
// Admin-only, like every other action on that page.
func (s *Server) handleHoverCacheClearGlobal(w http.ResponseWriter, r *http.Request) {
	if s.thumbDir == "" {
		writeJSON(w, hoverCacheClearResp{OK: true})
		return
	}
	removed, bytes, err := thumbcache.ClearHoverCache(s.thumbDir, nil)
	if err != nil {
		s.internalError(w, err)
		return
	}
	s.refreshHoverCacheStats(r.Context())
	writeJSON(w, hoverCacheClearResp{OK: true, Deleted: removed, Bytes: bytes})
}

// handleHoverCacheClearLibrary removes only the hover-preview frames
// belonging to files in one library — the library settings card's own
// "Clear hover preview cache" action, for an operator who wants to shrink
// or refresh one library's frames without touching any other library's.
func (s *Server) handleHoverCacheClearLibrary(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.library(r.Context(), id); err != nil {
		jsonError(w, http.StatusNotFound, "library not found")
		return
	}
	if !caller(r).canWrite(id) {
		jsonError(w, http.StatusForbidden, "library admin access required")
		return
	}
	if s.thumbDir == "" {
		writeJSON(w, hoverCacheClearResp{OK: true})
		return
	}
	ids, err := s.store.FileIDsForLibrary(r.Context(), id)
	if err != nil {
		s.internalError(w, err)
		return
	}
	idSet := make(map[string]struct{}, len(ids))
	for _, fid := range ids {
		idSet[fid] = struct{}{}
	}
	removed, bytes, err := thumbcache.ClearHoverCache(s.thumbDir, idSet)
	if err != nil {
		s.internalError(w, err)
		return
	}
	s.refreshHoverCacheStats(r.Context())
	writeJSON(w, hoverCacheClearResp{OK: true, Deleted: removed, Bytes: bytes})
}
