package server

// This mirrors internal/server/keyframes.go's 202-while-working shape
// deliberately, per the enhance-subtitles tracker item's finding 13: that
// endpoint already learned the hard way (commit 70d5ac9) that a
// Cache-Control allowing a client's own HTTP cache to hold onto a 200 by
// URL alone goes stale the moment the underlying file changes under an
// unchanged URL. The waveform is exposed to that identically, and worse —
// the subtitle editor and the video cutter both rewrite the file's bytes
// under this same URL by design.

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
	"github.com/tidecomb/tidecomb-server/internal/waveform"
)

// waveformRenderTimeout bounds one waveform decode. Sized like
// keyframeRenderTimeout: generous, because finding 7 extrapolates a
// worst-case SMB-hosted file to ~160s and the maintainer's real files run
// larger still, and a probe that hits this only costs one waveSem slot —
// the request that started it has already answered 202 and moved on.
const waveformRenderTimeout = 20 * time.Minute

// defaultWaveformBuckets is used when ?buckets= is omitted. The item's
// own estimate ("~2000 buckets is ~2 KB of JSON") is what this matches.
const defaultWaveformBuckets = 2000

// maxWaveformBuckets bounds the ?buckets= parameter so a request cannot
// force an arbitrarily large decode-side allocation or JSON response.
const maxWaveformBuckets = 20000

// waveformResponse is GET /api/files/{id}/waveform's 200 body, and also
// exactly what is written to the on-disk cache entry — the cache file is
// served back as-is rather than re-marshaled per request, mirroring
// keyframeIndexResponse.
//
// Peaks is a plain []byte: encoding/json marshals a byte slice as a
// base64 string automatically, which is what keeps ~2000 buckets close to
// the item's ~2 KB estimate — a JSON array of small integers would run
// several times larger for the same data.
type waveformResponse struct {
	Peaks []byte `json:"peaks"`
}

// handleWaveform serves a file's audio waveform as a peak-amplitude
// envelope: GET /api/files/{id}/waveform[?buckets=N] -> {"peaks": "<base64>"}.
//
// 200 once cached, 202 (+ Retry-After) while a render is running, 404 for
// a file with no audio stream, 503 when the render budget (waveSem) is
// full. Follows internal/server/keyframes.go's mechanism exactly (finding
// 13): a whole-file audio decode never blocks the request — it starts in
// the background (or confirms one is already running for this exact cache
// key) and returns immediately, and the client is expected to poll and
// show an empty lane until it fills rather than a spinner.
//
// No canWrite gate: like /api/files/{id}/keyframes, this only ever reads
// the file.
func (s *Server) handleWaveform(w http.ResponseWriter, r *http.Request) {
	rec := s.fileByID(w, r)
	if rec == nil {
		return
	}
	lib, err := s.library(r.Context(), rec.Library)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	kind := fileKind(rec, lib)
	if kind != config.MediaTypeVideo && kind != config.MediaTypeAudio {
		jsonError(w, http.StatusNotFound, "no waveform for this file")
		return
	}
	if rec.AudioCodec == nil || *rec.AudioCodec == "" {
		jsonError(w, http.StatusNotFound, "this file has no audio stream")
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

	buckets := defaultWaveformBuckets
	if q := r.URL.Query().Get("buckets"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 1 || n > maxWaveformBuckets {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("buckets must be an integer between 1 and %d", maxWaveformBuckets))
			return
		}
		buckets = n
	}

	// {mtime}-{size} is what makes this cache correct across an edit that
	// rewrites the file's bytes: a stage-2/stage-4 save gets a new cache
	// key and orphans its old render rather than serving stale data back
	// under the same name.
	cache := filepath.Join(s.thumbDir,
		fmt.Sprintf("wave%d-%s-%d-%d.json", buckets, rec.ID, info.ModTime().Unix(), info.Size()))

	if data, err := os.ReadFile(cache); err == nil {
		w.Header().Set("Content-Type", "application/json")
		// Not cacheable by the client's own HTTP layer — see the package
		// comment above and keyframes.go's identical bug (finding 13).
		w.Header().Set("Cache-Control", "no-store")
		w.Write(data)
		return
	}

	if !waveform.Available() {
		jsonError(w, http.StatusServiceUnavailable, "ffmpeg is not available on the server")
		return
	}

	switch s.beginWaveRender(cache) {
	case waveAtCapacity:
		w.Header().Set("Retry-After", "2")
		jsonError(w, http.StatusServiceUnavailable, "waveform rendering is at capacity")
	case waveAlreadyRunning:
		writeWavePending(w)
	case waveStarted:
		s.runWaveRender(cache, abs, buckets, info.Size())
		writeWavePending(w)
	}
}

// waveStartResult is beginWaveRender's outcome.
type waveStartResult int

const (
	waveStarted waveStartResult = iota
	waveAlreadyRunning
	waveAtCapacity
)

// beginWaveRender claims a waveSem slot for cache unless one is already
// in flight for the same cache path, in which case it reports that
// instead of starting a redundant second render over the same bytes.
func (s *Server) beginWaveRender(cache string) waveStartResult {
	s.waveMu.Lock()
	defer s.waveMu.Unlock()
	if _, ok := s.waveInFlight[cache]; ok {
		return waveAlreadyRunning
	}
	select {
	case s.waveSem <- struct{}{}:
		s.waveInFlight[cache] = struct{}{}
		return waveStarted
	default:
		return waveAtCapacity
	}
}

// finishWaveRender gives back what beginWaveRender claimed.
func (s *Server) finishWaveRender(cache string) {
	s.waveMu.Lock()
	delete(s.waveInFlight, cache)
	s.waveMu.Unlock()
	<-s.waveSem
}

// runWaveRender decodes abs in the background and writes the result to
// cache. Runs on the server's own lifetime context (s.ctx), not the
// request's, for the same reason runKeyframeRender does: the request has
// already returned a 202 by the time this starts, so a client
// disconnecting must not cancel a render that may still be running
// minutes later.
//
// size is logged alongside the elapsed time for the same diagnostic
// reason keyframes.go logs it: this decode reads the whole file (finding
// 7), so its cost is a property of the storage it sits on, and knowing
// that from the server log is cheaper than reproducing a slow-waveform
// report from scratch.
func (s *Server) runWaveRender(cache, abs string, buckets int, size int64) {
	go func() {
		defer s.finishWaveRender(cache)
		ctx, cancel := context.WithTimeout(s.ctx, waveformRenderTimeout)
		defer cancel()
		start := time.Now()
		peaks, err := waveform.Peaks(ctx, abs, buckets)
		elapsed := time.Since(start)
		if err != nil {
			slog.Error("waveform render", "path", abs, "size_mb", size>>20, "elapsed", elapsed, "err", err)
			return
		}
		slog.Info("waveform render", "path", abs, "size_mb", size>>20, "buckets", len(peaks), "elapsed", elapsed)
		if err := writeWaveCache(cache, peaks); err != nil {
			slog.Error("writing waveform cache", "cache", cache, "err", err)
		}
	}()
}

// writeWaveCache writes the render result to cache via a temp-then-rename,
// so a concurrent request never observes a partially written file and a
// crash mid-write leaves only an abandoned temp behind. ".wave-" is
// registered in thumbcache.TempPrefixes for exactly that leftover.
func writeWaveCache(cache string, peaks []uint8) error {
	data, err := json.Marshal(waveformResponse{Peaks: peaks})
	if err != nil {
		return err
	}
	dir := filepath.Dir(cache)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".wave-*.json")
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

// writeWavePending answers the "still working" case: 202, Retry-After: 1
// — the same one-second poll interval keyframes.go's own comment
// cross-references — and a small body rather than an empty one so a
// client can tell this apart from any other 202 it might see.
func writeWavePending(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]string{"status": "pending"})
}
