package server

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
	"github.com/tidecomb/tidecomb-server/internal/thumbembed"
)

// thumbnailPatch is the JSON body of a thumbnail pick: a seek offset and
// an optional crop. Omitting crop means the full frame — the "use the full
// frame" toggle's wire shape (TC-0109:
// crop travels normalised,
// never as client pixels, since the browser may be scrubbing an HLS
// transcode at a different resolution than the file's own).
type thumbnailPatch struct {
	Time float64    `json:"time"`
	Crop *cropInput `json:"crop"`
}

// cropInput is a crop rectangle as fractions (0..1) of the source frame's
// own width and height, X,Y being the top-left corner.
type cropInput struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

// validateThumbnailTime mirrors normalizeChapters' start-offset check: a
// finite, non-negative time that is before the end of the file once the
// duration is actually known. The past-the-end fallback to frame 0 that
// thumbembed.Apply already has (for a clip shorter than the library's
// default offset) stays — this rejects only a request that could never
// land on a real frame, not one thumbembed itself already copes with.
func validateThumbnailTime(t, duration float64) error {
	if math.IsNaN(t) || math.IsInf(t, 0) || t < 0 {
		return fmt.Errorf("time %v is not a valid offset", t)
	}
	if duration > 0 && t >= duration {
		return fmt.Errorf("time %.3fs is at or past the end of the file (%.3fs)", t, duration)
	}
	return nil
}

// validateCrop checks a crop rect is within 0..1 with non-zero extent and
// converts it to a thumbembed.Rect. nil in is nil out — the full-frame
// case.
func validateCrop(c *cropInput) (*thumbembed.Rect, error) {
	if c == nil {
		return nil, nil
	}
	for _, f := range []struct {
		name string
		v    float64
	}{{"x", c.X}, {"y", c.Y}, {"w", c.W}, {"h", c.H}} {
		if math.IsNaN(f.v) || math.IsInf(f.v, 0) || f.v < 0 || f.v > 1 {
			return nil, fmt.Errorf("crop.%s must be between 0 and 1", f.name)
		}
	}
	if c.W <= 0 || c.H <= 0 {
		return nil, fmt.Errorf("crop must have a non-zero width and height")
	}
	if c.X+c.W > 1 {
		return nil, fmt.Errorf("crop.x + crop.w must not exceed 1")
	}
	if c.Y+c.H > 1 {
		return nil, fmt.Errorf("crop.y + crop.h must not exceed 1")
	}
	return &thumbembed.Rect{X: c.X, Y: c.Y, W: c.W, H: c.H}, nil
}

// handleThumbnailPick embeds a chosen frame — cropped, per the request —
// into a video file as its cover-art stream, replacing any existing one.
// This is the write half of the manual "set this as the thumbnail" action
// internal/thumbembed's package comment names; thumbembed.Apply does the
// actual remux.
//
// Modelled on handleChapterUpdate line for line: the same gates (library
// write access, video-only, ffmpeg present, writable mount), the same
// writeEvent telemetry, the same RefreshFile-then-re-read response. No new
// authorisation concept and no new per-file database column — the
// cover-art stream is the state, exactly as db.VideoMeta.CoverStream
// already records it.
func (s *Server) handleThumbnailPick(w http.ResponseWriter, r *http.Request) {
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
	if fileKind(f, lib) != config.MediaTypeVideo {
		jsonError(w, http.StatusBadRequest, "thumbnail picking is supported for video files only")
		return
	}
	if !thumbembed.Available() {
		jsonError(w, http.StatusServiceUnavailable, "ffmpeg is not available on the server")
		return
	}

	var patch thumbnailPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	duration := 0.0
	if f.Duration != nil {
		duration = *f.Duration
	}
	if err := validateThumbnailTime(patch.Time, duration); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	crop, err := validateCrop(patch.Crop)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}

	abs, err := s.absPath(r.Context(), f)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if !pathWritable(lib.Path) {
		jsonError(w, http.StatusConflict,
			"library is not writable by the server: mount it read-write and run the container as a user that owns the media files")
		return
	}

	// f.CoverStream (db.VideoMeta.CoverStream) names any cover the file
	// already carries, so a second pick replaces it rather than appending
	// beside it (finding 2) — nil on a file's first pick, same as the scan
	// backfill's only case.
	if _, err := thumbembed.Apply(r.Context(), abs, thumbembed.Options{
		OffsetSeconds:      patch.Time,
		Crop:               crop,
		ReplaceStreamIndex: f.CoverStream,
		RestoreRating:      f.Rating,
	}); err != nil {
		s.report(r.Context(), telemetry.Signal{
			Event: writeEvent(err), Library: f.Library, FileID: f.ID,
			Path: f.Path, Detail: "picking a thumbnail", Err: err,
		})
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	if _, _, err := scan.RefreshFile(r.Context(), s.store, *lib, f.ID); err != nil {
		slog.ErrorContext(r.Context(), "reindexing after a thumbnail pick",
			"library", f.Library, "path", f.Path, "err", err)
		jsonError(w, http.StatusInternalServerError, "file written but reindex failed: "+err.Error())
		return
	}

	// Return the refreshed record so the UI reflects exactly what was
	// re-read from the file — same pattern as handleChapterUpdate.
	results, _, err := search.Run(r.Context(), s.store, search.Query{ID: f.ID})
	if err == nil && len(results) > 0 {
		writeJSON(w, results[0])
		return
	}
	writeJSON(w, f)
}

// handleThumbnailPreview renders the exact frame a pick would embed —
// cropped, per the request — and returns it as a JPEG, without writing
// anything. Exists because the browser's own <video> playback is not
// always trustworthy for picking a frame: under the HLS transcode
// fallback (internal/server/hlsstream.go) the browser is seeking a
// re-encoded copy with its own keyframes, which can land a frame or two
// away from what thumbembed.Preview's `-ss` grabs from the original file
// — most visible right around a cut. This lets a person catch that by
// looking at the real thing before committing, rather than the crop box
// living on a canvas grab of the <video> and hoping.
//
// GET, not POST: the whole point is to be usable as a plain <img src>,
// the same way /thumb is. No mount-writable gate (unlike the pick
// itself) — a preview only ever reads the file, and a currently
// read-only mount does not change what frame is really there.
func (s *Server) handleThumbnailPreview(w http.ResponseWriter, r *http.Request) {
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
	if fileKind(f, lib) != config.MediaTypeVideo {
		jsonError(w, http.StatusBadRequest, "thumbnail preview is supported for video files only")
		return
	}
	if !thumbembed.Available() {
		jsonError(w, http.StatusServiceUnavailable, "ffmpeg is not available on the server")
		return
	}

	q := r.URL.Query()
	t, err := strconv.ParseFloat(q.Get("t"), 64)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "t must be a number")
		return
	}
	duration := 0.0
	if f.Duration != nil {
		duration = *f.Duration
	}
	if err := validateThumbnailTime(t, duration); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Crop is optional — omitted entirely (no x/y/w/h at all) means the
	// full frame, the same "use the full frame" toggle wire shape the
	// pick's JSON body uses.
	var crop *thumbembed.Rect
	if q.Has("x") || q.Has("y") || q.Has("w") || q.Has("h") {
		var in cropInput
		var perr error
		for _, f := range []struct {
			name string
			dst  *float64
		}{{"x", &in.X}, {"y", &in.Y}, {"w", &in.W}, {"h", &in.H}} {
			v, err := strconv.ParseFloat(q.Get(f.name), 64)
			if err != nil {
				perr = fmt.Errorf("crop.%s must be a number", f.name)
				break
			}
			*f.dst = v
		}
		if perr != nil {
			jsonError(w, http.StatusBadRequest, perr.Error())
			return
		}
		crop, err = validateCrop(&in)
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	abs, err := s.absPath(r.Context(), f)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	// One uncached ffmpeg frame grab per request: a render slot
	// (rendergate.go).
	release, err := s.renders.acquire(r.Context(), gateKey(caller(r)), renderWait)
	if err != nil {
		renderBusy(w, err)
		return
	}
	data, err := thumbembed.Preview(r.Context(), abs, t, crop)
	release()
	if err != nil {
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	// Ephemeral by construction — every request names its own exact
	// time+crop, so there is nothing to cache and no version token to
	// invalidate (contrast /thumb, which is cached and versioned).
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write(data)
}
