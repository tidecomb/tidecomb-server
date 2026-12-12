package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/hoverframes"
	"github.com/tidecomb/tidecomb-server/internal/nice"
)

// hoverRenderTimeout bounds one hover-preview frame render. Measured cost is
// ~0.1-0.3s per frame (see the item's finding 2) even on modest hardware, so
// this is a generous ceiling meant to catch a genuinely stuck render (a cold
// network-mounted source, a hung decode) rather than to be tight.
const hoverRenderTimeout = 10 * time.Second

// handleFilePreview serves one frame of a video's hover-preview slideshow:
// GET /files/{id}/preview/{n} -> image/jpeg. n indexes into the offset
// ladder internal/hoverframes computes from the file's duration and the
// library's configured frame count — the ladder is entirely server-side so
// no client (web, Mac, iOS) computes or drifts from it independently.
//
// 404 covers every reason there is no such frame: the library has hover
// preview off, the file is not video, its duration is unknown, or n is past
// the end of this file's own set — deliberately the same response for all
// of them, since a client that cannot tell "not configured" from
// "out of range" needs no such distinction: either way it holds the current
// frame (or the poster) and stops asking.
//
// Like /thumb and /view, callers may send an unread `v=` (the file's `size`
// at request-build time) purely to cache-bust the browser's own HTTP cache
// after a write changes what a given (id, mtime, t) would otherwise still
// resolve to. See serveImage's comment; the same reasoning applies here.
func (s *Server) handleFilePreview(w http.ResponseWriter, r *http.Request) {
	rec := s.fileByID(w, r)
	if rec == nil {
		return
	}
	lib, err := s.library(r.Context(), rec.Library)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if !lib.HoverPreviewEnabled() || fileKind(rec, lib) != config.MediaTypeVideo || rec.Duration == nil ||
		noVideoStream(rec) {
		jsonError(w, http.StatusNotFound, "no hover-preview frame for this file")
		return
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 0 {
		jsonError(w, http.StatusBadRequest, "invalid n")
		return
	}
	offsets := hoverframes.Offsets(*rec.Duration, lib.HoverPreviewFrameCount())
	if n >= len(offsets) {
		jsonError(w, http.StatusNotFound, "no hover-preview frame for this file")
		return
	}
	t := offsets[n]
	maxEdge := lib.HoverPreviewFrameWidth()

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

	// Same key shape as serveImage's (kind, maxEdge, id, mtime, size, t),
	// just with kind "hover" — a distinct kind rather than reusing "thumb"
	// so thumbcache.ParseName can be taught it separately (it now is; see
	// isKind) and so a future differently-aged eviction policy for hover
	// frames (the item's stage 3) needs no new naming scheme.
	cache := filepath.Join(s.thumbDir,
		fmt.Sprintf("hover%d-%s-%d-%d-%g.jpg", maxEdge, rec.ID, info.ModTime().UnixNano(), info.Size(), t))
	if _, err := os.Stat(cache); err != nil {
		if !s.acquireHoverRender() {
			w.Header().Set("Retry-After", "2")
			jsonError(w, http.StatusServiceUnavailable,
				"hover-preview rendering is at capacity")
			return
		}
		defer s.releaseHoverRender()

		ctx, cancel := context.WithTimeout(r.Context(), hoverRenderTimeout)
		defer cancel()
		if err := renderHoverFrame(ctx, abs, cache, t, maxEdge); err != nil {
			// The client left (the pointer moved to another tile, which
			// cancels its unfinished frames): nothing failed and nobody is
			// listening. Only a render that broke on its own is an error.
			if r.Context().Err() != nil {
				return
			}
			s.internalError(w, fmt.Errorf("hover preview for %s: %w", rec.Path, err))
			return
		}
		// Stage 3's byte cap: account for what was just written, and let
		// maybeEnforceHoverCap decide whether that crossed it. Cheap on the
		// common path — see its own comment — so this never delays the
		// response.
		if written, err := os.Stat(cache); err == nil {
			s.maybeEnforceHoverCap(written.Size())
		}
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeFile(w, r, cache)
}

// acquireHoverRender reserves one of the server's bounded hover-preview
// render slots, sized like DefaultConvertWorkers() (finding 3: the web grid
// has no virtualization and pages at 200 tiles, so a careless
// implementation would put hundreds of concurrent ffmpeg calls in flight
// from one mouse sweep). Non-blocking, mirroring fallbacks.acquireEncode's
// shape: a full budget answers 503 immediately rather than queuing, since
// the client's hold-until-ready rule already turns "not ready yet" into
// the graceful degradation story — an unbounded queue would only delay
// that, not prevent the pile-up.
func (s *Server) acquireHoverRender() bool {
	select {
	case s.hoverSem <- struct{}{}:
		return true
	default:
		return false
	}
}

// releaseHoverRender gives back a slot acquireHoverRender reserved.
func (s *Server) releaseHoverRender() {
	<-s.hoverSem
}

// renderHoverFrame extracts one hover-preview frame. It deliberately does
// not call generateImage/ffmpegFrame (media.go): those run at normal
// process priority, which is correct for an interactive /thumb or /view
// request but wrong here — a hover sweep can trigger many renders per
// second, none of them individually as urgent as a request a user is
// actually waiting on. nice.CommandContext runs the ffmpeg child under the
// server's configured niceness (internal/nice), so it yields under
// contention rather than competing with /thumb, /view or a live transcode;
// the passed ctx is what actually bounds the render, since
// exec.CommandContext underneath nice.CommandContext kills the process on
// timeout or client disconnect.
//
// Otherwise this is ffmpegFrame's own recipe exactly (-ss before -i for a
// keyframe seek, the same scale filter, the same temp-then-rename so a
// concurrent request never sees partial output) — hover frames are video
// frame grabs and nothing else, so none of generateImage's HEIC/RAW/cover
// branches apply.
func renderHoverFrame(ctx context.Context, src, dst string, t float64, maxEdge int) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	// ".img-" is the same temp prefix generateImage uses for every other
	// render (thumbcache.TempPrefixes already recognizes it as an abandoned
	// in-flight write if the process dies mid-render), so this needs no new
	// prefix registered there.
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".img-*.jpg")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpName)

	args := []string{"-v", "error"}
	if t > 0 {
		args = append(args, "-ss", strconv.FormatFloat(t, 'f', -1, 64))
	}
	args = append(args,
		"-i", src,
		"-frames:v", "1",
		"-vf", fmt.Sprintf(
			"scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2",
			maxEdge, maxEdge),
		"-q:v", "4",
		"-y", "-f", "image2", tmpName,
	)
	if out, err := nice.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg (hover): %v: %s", err, out)
	}
	return os.Rename(tmpName, dst)
}
