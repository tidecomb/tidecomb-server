package server

// The 202-while-working shape in this file, and why it deliberately differs
// from hoverpreview.go's blocking render, is written up in
// TC-0123.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/keyframes"
)

// keyframeRenderTimeout bounds one keyframe-index probe. Generous: the
// video cutter item's finding 3 extrapolates an SMB-hosted 1GB file to
// ~160s, and the maintainer's real files run larger still, so this is
// sized to comfortably outlast that rather than to be tight. A probe that
// hits this only costs one keyframeSem slot until it fires — the request
// that started it has already returned a 202 and moved on.
const keyframeRenderTimeout = 20 * time.Minute

// keyframeIndexResponse is GET /api/files/{id}/keyframes' 200 body, and
// also exactly what is written to the on-disk cache entry for the
// whole-file case — the cache file is served back as-is rather than
// re-marshaled per request.
type keyframeIndexResponse struct {
	Times []float64 `json:"times"`
}

// handleKeyframes serves the video cutter's keyframe index:
// GET /api/files/{id}/keyframes -> {"times": [...]}, ascending seconds,
// every timestamp a real keyframe -c copy may cut on.
//
// 200 once a whole-file probe is cached, 202 (+ Retry-After) while one is
// running, 404 when the file has no video stream or is unavailable, 503
// when the render budget (keyframeSem) is full. One mechanism has to cover
// both the 0.17s warm-local case and the 160s cold-SMB case (finding 3), so
// a whole-file cache miss never blocks the request on the probe itself: it
// starts the probe in the background (or confirms one is already running
// for this exact cache key) and returns immediately. The client is
// expected to poll and, until the index fills, show an empty keyframe lane
// rather than a spinner — [[no-loading-indicators-wait-instead]].
//
// An optional from/to window (both required together, seconds, to > from)
// bypasses the cache and answers synchronously: internal/keyframes.Index's
// own doc comment measured a bounded probe at ~0.26s, cheap enough to
// serve inline, and this is what lets a future bounded use reach the probe
// without a second endpoint. Stage 3 (the web cutter) never sends these.
//
// No canWrite gate: like /api/files/{id}/thumbnail/preview, this only ever
// reads the file, so a currently read-only mount does not change what its
// keyframes are.
func (s *Server) handleKeyframes(w http.ResponseWriter, r *http.Request) {
	rec := s.fileByID(w, r)
	if rec == nil {
		return
	}
	lib, err := s.library(r.Context(), rec.Library)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if fileKind(rec, lib) != config.MediaTypeVideo {
		jsonError(w, http.StatusNotFound, "no keyframe index for this file")
		return
	}
	abs, err := s.absPath(r.Context(), rec)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	info, err := os.Stat(abs)
	if err != nil {
		jsonError(w, http.StatusNotFound, "media file not available (library unmounted?)")
		return
	}

	q := r.URL.Query()
	if q.Has("from") || q.Has("to") {
		s.handleKeyframesWindowed(w, r, rec.Path, abs, q)
		return
	}

	// {mtime}-{size} is what makes this cache correct across a cut
	// (finding 19): a rewritten file gets a new cache key and orphans its
	// old index rather than serving stale data back under the same name.
	cache := filepath.Join(s.thumbDir,
		fmt.Sprintf("keyframes-%s-%d-%d.json", rec.ID, info.ModTime().Unix(), info.Size()))

	if data, err := os.ReadFile(cache); err == nil {
		w.Header().Set("Content-Type", "application/json")
		// ⚠️ Not cacheable by the *client's* own HTTP layer, even though
		// the server-side answer (the file above) very much is. That
		// distinction is the whole bug this replaced: `{mtime}-{size}`
		// makes the on-disk cache file correct across a cut (finding 19),
		// but this handler's URL carries neither — `/api/files/{id}/keyframes`
		// never changes — so a browser's `fetch` cache or `URLSession`'s
		// default `URLCache`, both of which cache a 200 by URL and happily
		// honor a day-long `max-age`, would keep answering a *stale*
		// pre-cut array from their own cache without ever asking this
		// handler again, regardless of how correctly this handler itself
		// re-derives the answer for the new file. Found reproducing "start
		// 0.933s is not a keyframe" identically on both native clients
		// *and* the web dashboard after a real cut — the one thing they
		// all three share is this response, not any client-side code.
		// `no-store` is deliberately stronger than a short `max-age`: nothing
		// about how long a keyframe index stays valid changed (a file that
		// truly hasn't been rewritten still answers just as fast, from the
		// on-disk file above), what changed is that this URL can silently
		// stop being the same answer at any moment a cut succeeds, which is
		// not a "cache expired" scenario any positive `max-age` models
		// correctly.
		w.Header().Set("Cache-Control", "no-store")
		w.Write(data)
		return
	}

	if !keyframes.Available() {
		jsonError(w, http.StatusServiceUnavailable, "ffprobe is not available on the server")
		return
	}

	switch s.beginKeyframeRender(cache) {
	case keyframeAtCapacity:
		w.Header().Set("Retry-After", "2")
		jsonError(w, http.StatusServiceUnavailable, "keyframe indexing is at capacity")
	case keyframeAlreadyRunning:
		writeKeyframePending(w)
	case keyframeStarted:
		s.runKeyframeRender(cache, abs, info.Size())
		writeKeyframePending(w)
	}
}

// handleKeyframesWindowed answers a bounded from/to probe inline, with no
// cache and no dedup: internal/keyframes.Index measured this shape at
// ~0.26s against a 636MB file, cheap enough to serve synchronously.
func (s *Server) handleKeyframesWindowed(w http.ResponseWriter, r *http.Request, recPath, abs string, q map[string][]string) {
	from, errFrom := strconv.ParseFloat(firstOr(q["from"], ""), 64)
	to, errTo := strconv.ParseFloat(firstOr(q["to"], ""), 64)
	if errFrom != nil || errTo != nil || from < 0 || to <= from {
		jsonError(w, http.StatusBadRequest, "from and to must both be numeric, from >= 0, and to > from")
		return
	}
	if !keyframes.Available() {
		jsonError(w, http.StatusServiceUnavailable, "ffprobe is not available on the server")
		return
	}
	times, err := keyframes.Index(r.Context(), abs, keyframes.NewWindow(from, to-from))
	if err != nil {
		s.internalError(w, fmt.Errorf("keyframe index (windowed) for %s: %w", recPath, err))
		return
	}
	writeJSON(w, keyframeIndexResponse{Times: nonNilTimes(times)})
}

// firstOr returns the first value of a url.Values-style slice, or def when
// empty. r.URL.Query().Get would do the same for a *url.Values, but the
// windowed handler takes a plain map so it can be unit-tested without
// constructing a request.
func firstOr(v []string, def string) string {
	if len(v) == 0 {
		return def
	}
	return v[0]
}

// nonNilTimes defaults a nil slice to an empty one, so the JSON body is
// always "[]" rather than "null" when a probe legitimately finds nothing.
func nonNilTimes(t []float64) []float64 {
	if t == nil {
		return []float64{}
	}
	return t
}

// keyframeStartResult is beginKeyframeRender's outcome.
type keyframeStartResult int

const (
	keyframeStarted keyframeStartResult = iota
	keyframeAlreadyRunning
	keyframeAtCapacity
)

// beginKeyframeRender claims a keyframeSem slot for cache unless one is
// already in flight for the same cache path, in which case it reports that
// instead of starting a redundant second probe over the same bytes.
func (s *Server) beginKeyframeRender(cache string) keyframeStartResult {
	s.keyframeMu.Lock()
	defer s.keyframeMu.Unlock()
	if _, ok := s.keyframeInFlight[cache]; ok {
		return keyframeAlreadyRunning
	}
	select {
	case s.keyframeSem <- struct{}{}:
		s.keyframeInFlight[cache] = struct{}{}
		return keyframeStarted
	default:
		return keyframeAtCapacity
	}
}

// finishKeyframeRender releases what beginKeyframeRender claimed.
func (s *Server) finishKeyframeRender(cache string) {
	s.keyframeMu.Lock()
	delete(s.keyframeInFlight, cache)
	s.keyframeMu.Unlock()
	<-s.keyframeSem
}

// runKeyframeRender probes abs in the background and writes the result to
// cache. It runs on the server's own lifetime context (s.ctx), not the
// request's: the request has already returned a 202 by the time this
// starts, so a client disconnecting must not cancel a probe that may still
// be running minutes later — only server shutdown should.
//
// size is logged alongside the elapsed time purely for diagnosis — this
// probe reads the whole file (finding 3), so its cost is a property of the
// storage it sits on, not of this package's own code, and "was this slow
// because of a network share / a contended USB bus, or because something
// regressed" used to require reproducing the report from scratch (see
// [[real-library-layout-for-verification]] and
// TC-0123). One log line per
// probe is enough to answer that from the server log directly next time.
func (s *Server) runKeyframeRender(cache, abs string, size int64) {
	go func() {
		defer s.finishKeyframeRender(cache)
		ctx, cancel := context.WithTimeout(s.ctx, keyframeRenderTimeout)
		defer cancel()
		start := time.Now()
		times, err := keyframes.Index(ctx, abs, keyframes.Window{})
		elapsed := time.Since(start)
		if err != nil {
			slog.Error("keyframe index", "path", abs, "size_mb", size>>20, "elapsed", elapsed, "err", err)
			return
		}
		slog.Info("keyframe index", "path", abs, "size_mb", size>>20, "keyframes", len(times), "elapsed", elapsed)
		if err := writeKeyframeCache(cache, times); err != nil {
			slog.Error("writing keyframe cache", "cache", cache, "err", err)
		}
	}()
}

// writeKeyframeCache writes the probe result to cache via a temp-then-rename,
// so a concurrent request never observes a partially written file and a
// crash mid-write leaves only an abandoned temp behind. ".keyframes-" is
// registered in thumbcache.TempPrefixes for exactly that leftover.
func writeKeyframeCache(cache string, times []float64) error {
	data, err := json.Marshal(keyframeIndexResponse{Times: nonNilTimes(times)})
	if err != nil {
		return err
	}
	dir := filepath.Dir(cache)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".keyframes-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, cache)
}

// writeKeyframePending answers the "still working" case: 202, Retry-After: 1
// (the same one-second poll interval the waveform's own 202 uses, per
// finding 3), and a small body rather than an empty one so a client can
// tell this apart from any other 202 it might see.
func writeKeyframePending(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]string{"status": "pending"})
}
