package server

import (
	"context"
	"fmt"
	"image"
	_ "image/jpeg" // decode config only, for renderEmbeddedCover's size check
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/hls"
	"github.com/tidecomb/tidecomb-server/internal/metrics"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/synccap"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// absPath resolves a file record to its absolute path via the
// library's configured base path.
func (s *Server) absPath(ctx context.Context, f *search.Result) (string, error) {
	lib, err := s.library(ctx, f.Library)
	if err != nil {
		return "", err
	}
	return filepath.Join(lib.Path, filepath.FromSlash(f.Path)), nil
}

// handleStream serves the media file itself. http.ServeContent
// honors HTTP Range requests, which is all a <video> element needs
// for instant seeking (direct play).
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	rec := s.fileByID(w, r)
	if rec == nil {
		return
	}
	abs, err := s.absPath(r.Context(), rec)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}

	// ?max_bitrate= asks for the file downsized to an audio sync bitrate
	// cap (internal/synccap) instead of the original — the download path a
	// device sync uses once it has decided (from a collection's /items
	// projection) that this file needs capping. The server does not
	// resolve collection membership here: the caller already knows which
	// cap applies and names it directly, the same way it already names
	// ?w= for a thumbnail size.
	if mb := r.URL.Query().Get("max_bitrate"); mb != "" {
		bitrate := synccap.Bitrate(mb)
		if !bitrate.Valid() {
			jsonError(w, http.StatusBadRequest,
				fmt.Sprintf("unknown max_bitrate %q (want one of %v)", mb, synccap.Bitrates))
			return
		}
		if rec.Type != string(config.MediaTypeAudio) {
			jsonError(w, http.StatusBadRequest, "max_bitrate is only valid for audio files")
			return
		}
		if rec.Bitrate != nil && synccap.ShouldTranscode(bitrate, *rec.Bitrate) {
			s.serveCappedAudio(w, r, rec, abs, bitrate)
			return
		}
		// Already at or below the cap, or the bitrate isn't known yet:
		// fall through and serve the original bytes below, exactly as an
		// uncapped request would. A cap is a ceiling, not a target.
	}

	// ?transcode=video is the offline-sync counterpart to ?max_bitrate=
	// above, for the video-transcode-on-download feature (tracker item
	// 2026-09-02_video-transcode-on-download): a device downloading this
	// file for offline playback has already decided, from its own platform
	// capability predicate, that it cannot decode the file as stored and
	// names that decision here. The server does not repeat that judgment —
	// it has no client to ask "can you play HEVC?" — it obeys the request
	// and produces a rendition, the same client-predicts-server-obeys split
	// the item calls out as a deliberate, narrow exception to the live
	// fallback's "trigger on failure, never on codec identity" rule.
	if tc := r.URL.Query().Get("transcode"); tc != "" {
		if tc != "video" {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("unknown transcode %q (want video)", tc))
			return
		}
		s.serveTranscodedVideo(w, r, rec, abs)
		return
	}

	f, err := os.Open(abs)
	if err != nil {
		jsonError(w, http.StatusNotFound, "media file not available (library unmounted?)")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		s.internalError(w, err)
		return
	}
	// ?download=1 turns the inline stream into a save: the browser's own
	// Download control and detail-page button both hit the stream endpoint,
	// and only differ in wanting an attachment disposition + a filename.
	if r.URL.Query().Get("download") != "" {
		w.Header().Set("Content-Disposition", attachment(filepath.Base(abs)))
	}
	// A strong validator, because this URL's *content can change under a
	// stable id*: converting a photo replaces the bytes, the name and the
	// type while every URL naming the file stays identical. Conversion no
	// longer carries the original's mtime across (internal/fsattr), so
	// mtime alone would in practice now change too — but Last-Modified is
	// still not load-bearing here, since a client's cached copy predating
	// the conversion could otherwise 304 in the gap before its own clock
	// catches up. Size closes that gap unconditionally, and ServeContent
	// gives If-None-Match precedence over If-Modified-Since.
	w.Header().Set("Etag", fmt.Sprintf(`"%x-%x"`, info.Size(), info.ModTime().UnixNano()))

	// Counted once for the whole response rather than per write: the question
	// this answers is "is this library being used at all", and a counter
	// updated per buffer would take a lock thousands of times to move a number
	// nobody reads at that resolution. A Range request counts only what it
	// actually served, which is what makes the total meaningful for seeking.
	counted := &countingWriter{ResponseWriter: w}
	http.ServeContent(counted, r, filepath.Base(abs), info.ModTime(), f)
	s.metrics.MediaBytesSent(rec.Library, rec.Type, counted.n)
}

// serveTranscodedVideo remuxes/re-encodes abs into whatever a device's
// ?transcode=video request means it cannot otherwise play, and serves the
// result as a whole file — the download counterpart to the live HLS
// fallback (internal/hls, internal/server/hlsstream.go), which runs the
// same codec recipe (hls.Options.EncodeArgs) as an on-demand stream
// instead of a file to save.
//
// Unlike serveCappedAudio below, this cannot stream straight into the
// response: a sync download resumes a broken transfer
// (BackgroundDownloadCenter on a flaky link is exactly the case this
// exists for), which needs a real Content-Length and Range support that a
// chunked ffmpeg pipe cannot offer — serveCappedAudio's own comment names
// this as exactly why its reasoning does not extend to video. So this
// remuxes to a **temp file** with remux.Run (atomic; nothing is left
// half-written if ffmpeg fails), serves that with http.ServeContent, and
// deletes it once the response is done. Nothing is cached: like the audio
// cap, and for the same SSD-lifespan reason the hls package's own doc
// comment gives for not caching the live fallback either.
func (s *Server) serveTranscodedVideo(w http.ResponseWriter, r *http.Request, rec *search.Result, abs string) {
	lib, err := s.library(r.Context(), rec.Library)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if fileKind(rec, lib) != config.MediaTypeVideo {
		jsonError(w, http.StatusBadRequest, "transcode=video is only valid for videos")
		return
	}
	if !remux.Available() {
		jsonError(w, http.StatusNotImplemented,
			"video transcoding needs ffmpeg, which is not installed")
		return
	}

	plan := hls.PlanFor(strv(rec.VideoCodec), strv(rec.AudioCodec))
	if plan.Video == hls.Copy {
		// As on the live fallback: copying High 10 or 4:2:2 H.264 would hand
		// the device the same picture it asked to have converted. No
		// WithRotation here, since an MP4 keeps the rotation a copy carries.
		plan = plan.WithPixFmt(s.videoFacts(abs).pixFmt)
	}
	if plan.EncodesVideo() {
		// Priced the same as a live viewer (hlsstream.go): a real re-encode
		// costs roughly a core of x264, so it draws from the same
		// --transcode-sessions budget rather than a second, independent
		// one — see fallbacks.oneShot's own comment for why.
		if !s.fallbacks.acquireEncode() {
			s.transcodeBusy(w)
			return
		}
		defer s.fallbacks.releaseEncode()
	} else {
		// A remux-only rendition still runs ffmpeg over the whole file and
		// writes a temp copy of it, so it takes a remux slot (TC-0183).
		if !s.fallbacks.acquireCopy() {
			s.transcodeBusy(w)
			return
		}
		defer s.fallbacks.releaseCopy()
	}

	scratch, err := os.MkdirTemp("", "tc-dl-transcode-*")
	if err != nil {
		s.internalError(w, err)
		return
	}
	defer os.RemoveAll(scratch)
	dst := filepath.Join(scratch, "out.mp4")

	o := hls.Options{Plan: plan, MaxWidth: s.transcodeMaxWidth, MaxHeight: s.transcodeMaxHeight}

	start := time.Now()
	err = remux.Run(r.Context(), remux.Spec{
		Src: abs, Dst: dst, Label: "download transcode", Prefix: "dltc",
		Args: downloadTranscodeArgs(o, rec), Format: "mp4",
	})
	elapsed := time.Since(start)
	if err != nil {
		s.report(r.Context(), telemetry.Signal{
			Library: rec.Library, FileID: rec.ID, Path: rec.Path,
			Detail: fmt.Sprintf("download transcode failed after %s: %v", elapsed, err),
			Err:    err,
		})
		s.internalError(w, err)
		return
	}

	f, err := os.Open(dst)
	if err != nil {
		s.internalError(w, err)
		return
	}
	defer f.Close()

	// ?download=1, same idiom as the original-bytes path above.
	if r.URL.Query().Get("download") != "" {
		name := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs)) + ".mp4"
		w.Header().Set("Content-Disposition", attachment(name))
	}
	w.Header().Set("Content-Type", "video/mp4")

	counted := &countingWriter{ResponseWriter: w}
	http.ServeContent(counted, r, "", time.Time{}, f)
	s.metrics.MediaBytesSent(rec.Library, rec.Type, counted.n)
}

// downloadTranscodeArgs is the ffmpeg output arguments for a download
// rendition: the shared codec recipe, plus the bitrate ceiling when the
// picture is really re-encoded (a copy has no rate to limit).
func downloadTranscodeArgs(o hls.Options, rec *search.Result) []string {
	args := []string{"-map", "0:v:0", "-map", "0:a:0?", "-sn", "-dn"}
	args = append(args, o.EncodeArgs()...)
	if o.Plan.EncodesVideo() {
		var bitrate int64
		var width, height int
		if rec.Bitrate != nil {
			bitrate = *rec.Bitrate
		}
		if rec.Width != nil && rec.Height != nil {
			width, height = *rec.Width, *rec.Height
		}
		if maxrate, bufsize, ok := o.DownloadRateCap(strv(rec.VideoCodec), bitrate, width, height); ok {
			args = append(args, "-maxrate:v", strconv.FormatInt(maxrate, 10),
				"-bufsize:v", strconv.FormatInt(bufsize, 10))
		}
	}
	// +faststart, not the frag_keyframe flavour serveCappedAudio needs:
	// remux.Run writes to a real, seekable temp file (unlike Stream's
	// pipe), so the ordinary faststart pass — which needs to seek back and
	// rewrite the header once the moov atom is known — is exactly what a
	// file meant to be saved and played locally wants.
	return append(args, "-movflags", "+faststart")
}

// serveCappedAudio transcodes abs down to bitrate and writes the result
// straight into the response — no cache, no temp file. A sync download
// never seeks (the client pulls the whole body, no Range request — see
// the tracker's audio-sync-bitrate-cap item), so there is nothing here
// that needs a seekable file, and holding a multi-track sync's worth of
// re-encoded audio in memory or on disk is exactly what this avoids. The
// accepted cost: the response carries no Content-Length (net/http falls
// back to chunked once nothing sets one), so a client cannot show a
// download percentage or resume a partial transfer — acceptable at audio
// sizes, and why this reasoning does not extend to video.
func (s *Server) serveCappedAudio(w http.ResponseWriter, r *http.Request, rec *search.Result, abs string, bitrate synccap.Bitrate) {
	args, err := synccap.Args(bitrate)
	if err != nil {
		// bitrate was already validated by the caller (handleStream); this
		// is synccap's own defense-in-depth check and is never expected to
		// fire from here.
		s.internalError(w, err)
		return
	}
	// -vn: an audio-kind file sometimes carries an embedded cover-art
	// "video" stream, which a bare -c:a leaves unmapped and can fail the
	// mux. -map_metadata 0: carries descriptive tags through, matching
	// internal/convert/policy.go's own audio re-encode. The
	// frag_keyframe+empty_moov+default_base_moof movflags produce a
	// fragmented MP4, which needs no seek back to write its moov table at
	// the front — the only reason muxing to a pipe is possible at all
	// (Run's ordinary movflags +faststart requires a seekable output) —
	// and is still a valid, standalone-playable .m4a once saved to disk.
	// One ffmpeg per request: it takes a remux slot (TC-0183), refused up
	// front with 503 + Retry-After, which the sync clients wait out.
	if !s.fallbacks.acquireCopy() {
		s.transcodeBusy(w)
		return
	}
	defer s.fallbacks.releaseCopy()

	args = append([]string{"-vn", "-map_metadata", "0"}, args...)
	// -frag_duration is what makes this a valid file. frag_keyframe cuts a
	// fragment only at a *video* keyframe, so an audio-only output is one
	// giant fragment, and on a pipe ffmpeg cannot seek back to write that
	// fragment's size: the moof is left with size 0 ("to end of file"), which
	// no player accepts. The bitrate probe still reads it, which is how it
	// went unnoticed: every mp3-sourced download came out unplayable on the
	// phone (measured 2026-11-15: 1477 decode errors vs 0 with 1 s fragments).
	args = append(args, "-movflags", "frag_keyframe+empty_moov+default_base_moof", "-frag_duration", "1000000")

	if r.URL.Query().Get("download") != "" {
		name := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs)) + "." + synccap.Ext
		w.Header().Set("Content-Disposition", attachment(name))
	}
	w.Header().Set("Content-Type", "audio/mp4")

	counted := &countingWriter{ResponseWriter: w}
	start := time.Now()
	err = remux.Stream(r.Context(), remux.StreamSpec{
		Src: abs, Label: "sync cap", Args: args, Format: "mp4", Out: counted,
	})
	elapsed := time.Since(start)
	s.metrics.MediaBytesSent(rec.Library, rec.Type, counted.n)
	if err != nil {
		// Headers — and very possibly some body bytes — are likely already
		// sent by the time ffmpeg fails, so there is no clean error
		// response left to send (the accepted cost of streaming straight
		// to the response instead of buffering to a temp file first, same
		// trade as the missing Content-Length above). Log only: this is a
		// developer detail, not something a collection owner acts on the
		// way a scan failure is.
		s.report(r.Context(), telemetry.Signal{
			Library: rec.Library, FileID: rec.ID, Path: rec.Path,
			Detail: fmt.Sprintf("sync transcode to %s failed after %s: %v", bitrate, elapsed, err),
			Err:    err,
		})
	}
}

// transcodeBusy answers a download whose --transcode-sessions budget is
// full: 503 with Retry-After, which both apps wait out (TC-0183).
func (s *Server) transcodeBusy(w http.ResponseWriter) {
	s.metrics.WorkRejected(metrics.WorkTranscode)
	w.Header().Set("Retry-After", "10")
	jsonError(w, http.StatusServiceUnavailable, errFallbackBusy.Error())
}

// countingWriter totals the body bytes written through it.
//
// It forwards ReadFrom for the same reason metrics' recorder does — this is
// the exact handler whose sendfile fast path matters — and counts what that
// path moved, which a plain Write wrapper would miss entirely.
type countingWriter struct {
	http.ResponseWriter
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}

func (c *countingWriter) ReadFrom(src io.Reader) (int64, error) {
	if rf, ok := c.ResponseWriter.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(src)
		c.n += n
		return n, err
	}
	n, err := io.Copy(c.ResponseWriter, src)
	c.n += n
	return n, err
}

func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *countingWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// attachment builds a Content-Disposition header that forces a download and
// suggests name. The quoted-string form only allows a sanitized ASCII name;
// a filename* param carries the real UTF-8 name for clients that honor it.
func attachment(name string) string {
	ascii := strings.Map(func(r rune) rune {
		if r < 0x20 || r == '"' || r == '\\' || r > 0x7e {
			return '_'
		}
		return r
	}, name)
	return fmt.Sprintf("attachment; filename=%q; filename*=UTF-8''%s",
		ascii, url.PathEscape(name))
}

// thumbSizes is the allow-list of max-edge widths the thumb endpoint will
// render, keeping the on-disk cache bounded regardless of the ?w= value.
var thumbSizes = map[int]bool{160: true, 320: true, 480: true, 640: true}

// handleThumb serves a small JPEG preview: a frame at ?t= seconds for
// videos, the (auto-rotated, HEIC-composed) image itself for photos. The
// max edge defaults to 640px; an optional ?w= selects a smaller cached
// size from the allow-list (grid views request small thumbnails). Generated
// by ffmpeg on first request and cached per size.
func (s *Server) handleThumb(w http.ResponseWriter, r *http.Request) {
	maxEdge := 640
	if v := r.URL.Query().Get("w"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || !thumbSizes[n] {
			jsonError(w, http.StatusBadRequest, "invalid w parameter")
			return
		}
		maxEdge = n
	}
	s.serveImage(w, r, "thumb", maxEdge)
}

// viewSizes is the allow-list of max-edge widths the view endpoint will
// render, bounding the on-disk cache exactly as thumbSizes does. The tiers
// exist because 2048px is visibly upscaled on the displays people actually
// own: a photo filling a 2560px-wide panel is stretched ~25%, and on 4K
// ~87%. The dashboard asks for the tier matching the viewer's *screen*
// rather than the current window, so entering fullscreen never triggers a
// second render.
var viewSizes = map[int]bool{2048: true, 2560: true, 3840: true}

// handleView serves a large browser-displayable JPEG — photo detail pages
// use it because most browsers cannot render HEIC. The max edge defaults to
// 2048px; an optional ?w= selects a larger cached tier from the allow-list.
func (s *Server) handleView(w http.ResponseWriter, r *http.Request) {
	maxEdge := 2048
	if v := r.URL.Query().Get("w"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || !viewSizes[n] {
			jsonError(w, http.StatusBadRequest, "invalid w parameter")
			return
		}
		maxEdge = n
	}
	s.serveImage(w, r, "view", maxEdge)
}

// fullMaxEdge caps the long edge of the Inspect rendering. It is a max edge
// rather than a megapixel budget on purpose: a 12000x2000 panorama is only
// 24 MP but exceeds what browsers reliably decode (iOS Safari has
// historically topped out between 4096 and 8192px a side), so bounding the
// long edge is what actually keeps the image displayable. 6000px carries
// classic 20-24 MP full-frame RAW at full resolution and decodes to roughly
// 100 MB, where a 48 MP file would need ~195 MB and start getting tabs
// reaped. Anything past this is a job for a native editor, not a browser.
const fullMaxEdge = 6000

// webNativePhoto reports whether a browser can decode the file as-is, which
// is what decides between handing over the original bytes and rendering.
// These are extensions, not sniffed content: extsByKind (internal/scan) only
// indexes heic/heif/jpeg/jpg/png/cr2 as photos, so the set is closed.
func webNativePhoto(ext string) bool {
	return ext == ".jpg" || ext == ".jpeg" || ext == ".png"
}

// handleFull serves the largest *displayable* rendering of a photo, capped
// at fullMaxEdge on the long edge. It backs the viewer's Inspect action —
// a deliberate click, never a side effect of zooming, because for HEIC and
// RAW it costs a decode and for everything else it costs the bytes.
//
// A web-native photo within the cap is handed over untouched, so the common
// case carries no generation loss; only files a browser cannot decode at all
// (HEIC, RAW) or that overrun the ceiling are re-encoded. Anything that is
// not a photo is 415 rather than a fall-through, so a caller learns that the
// action does not apply instead of receiving a video's poster frame.
func (s *Server) handleFull(w http.ResponseWriter, r *http.Request) {
	rec := s.fileByID(w, r)
	if rec == nil {
		return
	}
	lib, err := s.library(r.Context(), rec.Library)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if fileKind(rec, lib) != config.MediaTypePhoto {
		jsonError(w, http.StatusUnsupportedMediaType,
			"only photos have a full-resolution rendering")
		return
	}
	abs, err := s.absPath(r.Context(), rec)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	ext := strings.ToLower(filepath.Ext(abs))
	if !webNativePhoto(ext) && !isHeif(abs) && !scan.IsRawPhoto(abs) {
		jsonError(w, http.StatusUnsupportedMediaType,
			"no full-resolution rendering for "+ext)
		return
	}
	// Unknown dimensions (extraction failed) take the render path: it
	// bounds what a browser is asked to decode, where a passthrough would
	// gamble the file is small.
	long := 0
	if rec.Width != nil {
		long = *rec.Width
	}
	if rec.Height != nil && *rec.Height > long {
		long = *rec.Height
	}
	if !webNativePhoto(ext) || long <= 0 || long > fullMaxEdge {
		s.serveImage(w, r, "full", fullMaxEdge)
		return
	}

	f, err := os.Open(abs)
	if err != nil {
		jsonError(w, http.StatusNotFound, "media file not available (library unmounted?)")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		s.internalError(w, err)
		return
	}
	// Same strong validator as the stream endpoint, for the same reason: a
	// conversion can replace these bytes under a stable id, so size has to
	// be part of the tag.
	w.Header().Set("Etag", fmt.Sprintf(`"%x-%x"`, info.Size(), info.ModTime().UnixNano()))
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeContent(w, r, filepath.Base(abs), info.ModTime(), f)
}

// handleDownloadJPEG serves a full-resolution JPEG conversion of a HEIC/HEIF
// photo as a download. Unlike handleView (a 2048px-max-edge preview), this is
// the full primary image at high quality, for a user who wants a portable copy
// of an Apple HEIC. It reuses the same libheif decode the dashboard already
// relies on, so it needs no new tool and no build change.
//
// HEIC *encoding* (via x265) does now happen, but elsewhere and deliberately:
// internal/photoconvert execs vips or sips for the user-driven convert action.
// Exec'ing a tool is arm's-length aggregation, not linking, so it puts no
// obligation on this code; the only duty is on redistributing the binaries,
// which the container does not do (they come from the distro) and which the
// macOS bundle already carries for ffmpeg. See the licensing note in
// TC-0024.
//
// Only HEIC/HEIF is offered here; everything else is already a portable
// format and its raw Download button suffices.
func (s *Server) handleDownloadJPEG(w http.ResponseWriter, r *http.Request) {
	rec := s.fileByID(w, r)
	if rec == nil {
		return
	}
	lib, err := s.library(r.Context(), rec.Library)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	abs, err := s.absPath(r.Context(), rec)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if fileKind(rec, lib) != config.MediaTypePhoto || !isHeif(abs) {
		jsonError(w, http.StatusUnsupportedMediaType,
			"only HEIC/HEIF photos can be converted to JPEG")
		return
	}
	if !haveHeifConvert() && !haveHeifThumbnailer() {
		jsonError(w, http.StatusNotImplemented,
			"HEIC conversion unavailable: install libheif (heif-convert)")
		return
	}
	info, err := os.Stat(abs)
	if err != nil {
		jsonError(w, http.StatusNotFound, "media file not available (library unmounted?)")
		return
	}
	cache := filepath.Join(s.thumbDir,
		fmt.Sprintf("jpegfull-%s-%d.jpg", rec.ID, info.ModTime().UnixNano()))
	if _, err := os.Stat(cache); err != nil {
		// A full-resolution HEIC decode: the heaviest render here, so it
		// draws from the same budget (rendergate.go).
		err := s.renders.do(r.Context(), cache, func() error {
			if _, err := os.Stat(cache); err == nil {
				return nil
			}
			release, err := s.renders.acquire(r.Context(), gateKey(caller(r)), renderWait)
			if err != nil {
				return err
			}
			defer release()
			return renderHeifFull(abs, cache)
		})
		if err != nil {
			if renderBusy(w, err) {
				return
			}
			s.internalError(w, fmt.Errorf("jpeg for %s: %w", rec.Path, err))
			return
		}
	}
	// The saved name is the source name with its extension swapped to .jpg.
	base := filepath.Base(abs)
	name := strings.TrimSuffix(base, filepath.Ext(base)) + ".jpg"
	w.Header().Set("Content-Disposition", attachment(name))
	http.ServeFile(w, r, cache)
}

// serveImage backs both handleThumb and handleView. Callers may also send a
// `v=` query parameter (the file's `size` at the time the URL was built) —
// it is deliberately never read here. Its only job is to change the URL
// after a write (e.g. picking a new video thumbnail), so the browser's own
// HTTP cache — keyed on the full URL, oblivious to Cache-Control's
// private/max-age once a response is already stored — can't keep serving a
// stale image for up to a day. Leave it unread; it is not dead code.
func (s *Server) serveImage(w http.ResponseWriter, r *http.Request, kind string, maxEdge int) {
	// Temporary — added to trace the "next photo" latency bug (2026-09-20).
	// Remove once the fix is verified. Logs no filename/path, only the
	// record id and durations, per this file's own "never log a library
	// path" convention.
	traceStart := time.Now()
	rec := s.fileByID(w, r)
	if rec == nil {
		return
	}
	lib, err := s.library(r.Context(), rec.Library)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	// Seek time only applies to videos; photos and audio cover art
	// always use offset 0 so the cache key stays stable regardless
	// of ?t=.
	mediaKind := fileKind(rec, lib)
	t := 0.0
	var coverStreamIndex *int
	if mediaKind == config.MediaTypeVideo {
		t = lib.ThumbSeekSeconds()
		// An embedded cover, when the file has one, is preferred over a
		// time-based frame grab — cheaper (a still image, not a video
		// decode) and deliberately chosen by whatever encoded the file.
		// Still overridden below by an explicit ?t=, same as the dynamic
		// path always has been: a live scrub request is more specific
		// than any automatic default.
		coverStreamIndex = rec.CoverStream
		if v := r.URL.Query().Get("t"); v != "" {
			parsed, err := strconv.ParseFloat(v, 64)
			if err != nil || parsed < 0 {
				jsonError(w, http.StatusBadRequest, "invalid t parameter")
				return
			}
			// Whole seconds, within the clip: t is part of the cache key,
			// so an arbitrary float forced a fresh render per value — a
			// way to keep the render budget and the cache busy for nothing
			// (TC-0183). No client asks for sub-second frames here.
			t = math.Round(parsed)
			if rec.Duration != nil && *rec.Duration > 0 && t > *rec.Duration {
				t = math.Floor(*rec.Duration)
			}
			coverStreamIndex = nil
		}
	}
	if mediaKind == config.MediaTypeVideo && noVideoStream(rec) && coverStreamIndex == nil {
		// Nothing to draw: running ffmpeg would only fail, and that failure
		// used to surface as a 500 for every tile and hover frame.
		jsonError(w, http.StatusNotFound, "this file has no video stream or cover picture")
		return
	}
	if mediaKind == config.MediaTypeAudio && noEmbeddedArtwork(rec) {
		// A scanned track with no embedded picture has nothing to draw.
		// Answering from the record keeps a first view over thousands of
		// art-less tracks from spawning an ffmpeg run, and taking a
		// render-gate slot, per tile just to learn what the scan knows
		// (a failed render is not cached). TC-0187.
		jsonError(w, http.StatusNotFound, "no embedded artwork")
		return
	}
	afterFileByID := time.Now()
	abs, err := s.absPath(r.Context(), rec)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	afterAbsPath := time.Now()
	info, err := os.Stat(abs)
	if err != nil {
		jsonError(w, http.StatusNotFound, "media file not available (library unmounted?)")
		return
	}
	afterStat := time.Now()

	// The id is stable for a record's lifetime, so the id + mtime + size +
	// timestamp uniquely identifies a rendering.
	//
	// mtime is in nanoseconds: two rotations within one second leave the
	// size unchanged, and the second would be served the first one's
	// render (TC-0242).
	//
	// Size is in the key alongside mtime, belt-and-suspenders: a photo
	// conversion replaces the file under the same record id, and while
	// conversion no longer carries the original's mtime across
	// (internal/fsattr) — so mtime alone would already disambiguate —
	// size still closes the gap for anything that could otherwise collide,
	// so a converted photo can never hit the cache entry rendered from the
	// file it replaced.
	// HEIC photos carry a render revision: renders made before they were
	// turned upright must not be served again. thumb_evict collects the old
	// ones.
	rev := ""
	if mediaKind == config.MediaTypePhoto && isHeif(abs) {
		rev = "-r1"
	}
	cache := filepath.Join(s.thumbDir,
		fmt.Sprintf("%s%d-%s-%d-%d-%g%s.jpg", kind, maxEdge, rec.ID, info.ModTime().UnixNano(), info.Size(), t, rev))
	cacheHit := true
	var generateMs int64
	if _, err := os.Stat(cache); err != nil {
		cacheHit = false
		genStart := time.Now()
		// One render per output however many requests ask for it, within
		// the caller's share of the render budget (rendergate.go).
		genErr := s.renders.do(r.Context(), cache, func() error {
			if _, err := os.Stat(cache); err == nil {
				return nil // a request just ahead of this one rendered it
			}
			release, err := s.renders.acquire(r.Context(), gateKey(caller(r)), renderWait)
			if err != nil {
				return err
			}
			defer release()
			if mediaKind == config.MediaTypeAudio {
				return generateAudioArtwork(abs, cache, maxEdge)
			}
			return generateImage(abs, cache, t, maxEdge, coverStreamIndex)
		})
		generateMs = time.Since(genStart).Milliseconds()
		if genErr != nil {
			if renderBusy(w, genErr) {
				return
			}
			if mediaKind == config.MediaTypeAudio && rec.Duration == nil {
				// Not scanned yet, so whether it has art is unknown and the
				// render was the probe: no embedded cover art is normal,
				// not a server error. A scanned track that has art and
				// fails to render is a real error and falls through.
				jsonError(w, http.StatusNotFound, "no embedded artwork")
				return
			}
			s.internalError(w, fmt.Errorf("%s for %s: %w", kind, rec.Path, genErr))
			return
		}
	}
	slog.Info("nav-trace serveImage",
		"kind", kind, "file", rec.ID, "max_edge", maxEdge, "source_size", info.Size(),
		"cache_hit", cacheHit,
		"file_by_id_ms", afterFileByID.Sub(traceStart).Milliseconds(),
		"abs_path_ms", afterAbsPath.Sub(afterFileByID).Milliseconds(),
		"stat_ms", afterStat.Sub(afterAbsPath).Milliseconds(),
		"generate_ms", generateMs,
		"total_before_serve_ms", time.Since(traceStart).Milliseconds())
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeFile(w, r, cache)
}

func tool(name string) func() bool {
	return sync.OnceValue(func() bool {
		_, err := exec.LookPath(name)
		return err == nil
	})
}

var (
	haveHeifThumbnailer = tool("heif-thumbnailer")
	haveHeifConvert     = tool("heif-convert")
	haveExiftool        = tool("exiftool")
)

// haveSips reports whether macOS's built-in `sips` is available. Darwin-gated
// like photoconvert's own sipsBackend, and for the same reason: sips decodes
// HEIC through Apple's ImageIO, which uses the M-series hardware HEVC engine
// (see internal/photoconvert's ~5x encode-side measurement); heif-thumbnailer/
// heif-convert are libheif's libde265 *software* decoder everywhere, Mac
// included. Measured 2026-09-21 on a Mac mini, same real test files: sips
// decode+resize+encode in one call at 0.27-0.33s against 1.2-1.8s for
// heif-thumbnailer's decode step alone (before its own ffmpegFrame re-encode).
var haveSips = sync.OnceValue(func() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	_, err := exec.LookPath("sips")
	return err == nil
})

func isHeif(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".heic" || ext == ".heif"
}

// generateImage renders one JPEG from a media file: seek to t (0 for
// photos), take one frame, cap the size at maxEdge. HEIC/HEIF is
// decoded with libheif (heif-thumbnailer or heif-convert), because
// ffmpeg cannot compose Apple's tiled primary image and its default
// stream selection can land on an auxiliary image (e.g. the semantic
// sky matte). Everything else uses ffmpeg, which handles EXIF
// auto-rotation. Writes via a temp file so concurrent requests never
// see partial output.
//
// coverStreamIndex, set only for a video whose container already carries
// an embedded cover-art stream (db.VideoMeta.CoverStream), is tried before
// the time-based frame grab — cheaper (a still image, not a video decode)
// and preferred when it's big enough for maxEdge. It falls through to the
// ordinary time-based path when the cover turns out too small or fails to
// extract, exactly as if there were no cover at all.
func generateImage(mediaPath, cachePath string, t float64, maxEdge int, coverStreamIndex *int) error {
	// Temporary — added to trace the "next photo" latency bug (2026-09-20/21).
	// Remove once the fix is verified. Numeric checkpoints only, no paths.
	traceT0 := time.Now()
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return err
	}
	traceT1 := time.Now()
	tmp, err := os.CreateTemp(filepath.Dir(cachePath), ".img-*.jpg")
	if err != nil {
		return err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())
	traceT2 := time.Now()

	switch {
	case isHeif(mediaPath) && (haveHeifThumbnailer() || haveHeifConvert()):
		err = renderHeif(mediaPath, tmp.Name(), maxEdge)
	case scan.IsRawPhoto(mediaPath) && haveExiftool():
		// Camera RAW: ffmpeg cannot decode it, so render its embedded JPEG.
		err = renderRaw(mediaPath, tmp.Name(), maxEdge)
	case coverStreamIndex != nil:
		if err = renderEmbeddedCover(mediaPath, tmp.Name(), *coverStreamIndex, maxEdge); err != nil {
			err = renderTimeBasedFrame(mediaPath, tmp.Name(), t, maxEdge)
		}
	default:
		err = renderTimeBasedFrame(mediaPath, tmp.Name(), t, maxEdge)
	}
	traceT3 := time.Now()
	if err != nil {
		return err
	}
	renameErr := os.Rename(tmp.Name(), cachePath)
	traceT4 := time.Now()
	slog.Info("nav-trace generateImage",
		"max_edge", maxEdge,
		"mkdir_ms", traceT1.Sub(traceT0).Milliseconds(),
		"createtemp_ms", traceT2.Sub(traceT1).Milliseconds(),
		"render_ms", traceT3.Sub(traceT2).Milliseconds(),
		"rename_ms", traceT4.Sub(traceT3).Milliseconds())
	return renameErr
}

// generateAudioArtwork renders an audio file's embedded picture to a sized
// JPEG. A file can carry several pictures (front, back, booklet), each a
// separate attached-picture stream; the first one is drawn, which is the one
// Apple Music and iTunes show and where taggers put the front cover. It is
// pinned (0:v:0) rather than left to ffmpeg's default stream choice, so
// which picture a track shows is a rule of ours, not of an ffmpeg release.
// Never upscaled: a small cover is served small, because an audio file has
// no frame to fall back to. Written via a temp file like generateImage.
func generateAudioArtwork(mediaPath, cachePath string, maxEdge int) error {
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(cachePath), ".img-*.jpg")
	if err != nil {
		return err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())
	if err := ffmpegFrameMap(mediaPath, tmp.Name(), 0, maxEdge, "0:v:0"); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), cachePath)
}

// renderTimeBasedFrame seeks to t and decodes one frame, falling back to
// the first frame when the seek lands past the end of the file — a clip
// shorter than the configured thumbnail offset (the library's
// thumb_time), which is ordinary for phone-shot videos. A 2-second clip
// still deserves a poster rather than a 500.
func renderTimeBasedFrame(mediaPath, dst string, t float64, maxEdge int) error {
	err := ffmpegFrame(mediaPath, dst, t, maxEdge)
	if err != nil && t > 0 {
		err = ffmpegFrame(mediaPath, dst, 0, maxEdge)
	}
	return err
}

// renderEmbeddedCover renders a video's embedded cover-art stream to a
// sized JPEG, but only when its native resolution is at least maxEdge on
// its long edge — a cover smaller than the requested tier is rejected
// (returns an error) rather than upscaled, so the caller falls back to a
// real decoded frame instead of serving an undersized, soft thumbnail
// next to full-resolution tiles from other videos in the same grid.
//
// The extraction itself re-encodes to JPEG unconditionally rather than
// attempting a stream copy for an already-JPEG cover: simpler and more
// robust (a stream copy fails outright on any codec/container mismatch),
// and still cheap — one small still image, never a video timeline.
func renderEmbeddedCover(mediaPath, dst string, streamIndex, maxEdge int) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".cover-*.jpg")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpName)

	args := []string{"-v", "error", "-i", mediaPath,
		"-map", fmt.Sprintf("0:%d", streamIndex), "-frames:v", "1",
		"-c:v", "mjpeg", "-y", "-f", "image2", tmpName}
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg cover extract: %v: %s", err, out)
	}

	f, err := os.Open(tmpName)
	if err != nil {
		return err
	}
	cfg, _, err := image.DecodeConfig(f)
	f.Close()
	if err != nil {
		return fmt.Errorf("decoding embedded cover: %w", err)
	}
	longEdge := cfg.Width
	if cfg.Height > longEdge {
		longEdge = cfg.Height
	}
	if longEdge < maxEdge {
		return fmt.Errorf("embedded cover (%dx%d) smaller than the requested tier (%d)",
			cfg.Width, cfg.Height, maxEdge)
	}
	return ffmpegFrame(tmpName, dst, 0, maxEdge)
}

// sipsJPEGQuality is sips's own 1-100 scale (not comparable to ffmpeg's
// -q:v). It is high because the output is an intermediate: ffmpegFrame
// re-encodes it, and sets the size of what is served.
const sipsJPEGQuality = 90

// renderHeif decodes a HEIC/HEIF primary image to a sized JPEG.
//
// On macOS, sips (ImageIO, Apple's hardware HEVC decoder) does the whole
// job in one call and wins on measurement — see haveSips's doc comment.
// Everywhere else: heif-thumbnailer decodes straight to the requested
// size, which is much cheaper than decoding the full image first;
// otherwise heif-convert produces the full-resolution primary image
// (libheif honors the grid and EXIF rotation). Either way ffmpeg does
// the final encode.
//
// That last step is not optional on the thumbnailer path, however cheap it
// looks to skip: **heif-thumbnailer writes PNG whatever the output file is
// named**, so it used to hand back a PNG called .jpg, which the cache then
// served as image/jpeg. Browsers sniff it and render it anyway, which is
// why nobody noticed — but a 5712px render came to 16.8 MB where the JPEG
// is near 1.5 MB, and that is paid on every view of every HEIC.
func renderHeif(mediaPath, dst string, maxEdge int) error {
	if haveSips() {
		// sips keeps the source's orientation tag over unturned pixels, so
		// it writes an intermediate and ffmpeg turns it.
		sized, err := os.CreateTemp(filepath.Dir(dst), ".heic-*.jpg")
		if err != nil {
			return err
		}
		sized.Close()
		defer os.Remove(sized.Name())
		execStart := time.Now()
		out, err := exec.Command("sips",
			"-s", "format", "jpeg",
			"-s", "formatOptions", strconv.Itoa(sipsJPEGQuality),
			"-Z", strconv.Itoa(maxEdge),
			mediaPath, "--out", sized.Name()).CombinedOutput()
		execMs := time.Since(execStart).Milliseconds()
		slog.Info("nav-trace renderHeif", "tool", "sips", "max_edge", maxEdge, "exec_ms", execMs)
		if err != nil {
			return fmt.Errorf("sips: %v: %s", err, out)
		}
		// sips exits 0 while printing "Error N" to stderr for some
		// unreadable inputs (the same gotcha photoconvert's sipsBackend
		// works around) — a missing or empty output is the real signal.
		if st, serr := os.Stat(sized.Name()); serr != nil || st.Size() == 0 {
			return fmt.Errorf("sips wrote no output: %s", out)
		}
		return ffmpegFrame(sized.Name(), dst, 0, maxEdge)
	}
	if haveHeifThumbnailer() {
		sized, err := os.CreateTemp(filepath.Dir(dst), ".heic-*.png")
		if err != nil {
			return err
		}
		sized.Close()
		defer os.Remove(sized.Name())
		execStart := time.Now()
		out, err := exec.Command("heif-thumbnailer",
			"-p", "-s", strconv.Itoa(maxEdge), mediaPath, sized.Name()).CombinedOutput()
		execMs := time.Since(execStart).Milliseconds()
		slog.Info("nav-trace renderHeif", "tool", "heif-thumbnailer", "max_edge", maxEdge, "exec_ms", execMs)
		if err != nil {
			return fmt.Errorf("heif-thumbnailer: %v: %s", err, out)
		}
		// Already at the requested size, so this is an encode, not a resize.
		return ffmpegFrame(sized.Name(), dst, 0, maxEdge)
	}
	full, err := os.CreateTemp(filepath.Dir(dst), ".heic-*.jpg")
	if err != nil {
		return err
	}
	full.Close()
	defer os.Remove(full.Name())
	execStart := time.Now()
	out, err := exec.Command("heif-convert", "-q", "90",
		mediaPath, full.Name()).CombinedOutput()
	execMs := time.Since(execStart).Milliseconds()
	slog.Info("nav-trace renderHeif", "tool", "heif-convert", "max_edge", maxEdge, "exec_ms", execMs)
	if err != nil {
		return fmt.Errorf("heif-convert: %v: %s", err, out)
	}
	return ffmpegFrame(full.Name(), dst, 0, maxEdge)
}

// renderRaw renders a camera RAW file's preview by extracting its embedded
// JPEG with exiftool, then downscaling with ffmpeg. RAW files carry a
// full-size JPEG the camera generated; using it is fast and needs no RAW
// developer, which is all a thumbnail/preview requires — the exposure-corrected
// develop happens only on an explicit convert (Phase 2). Same extract-then-
// downscale shape as renderHeif.
func renderRaw(mediaPath, dst string, maxEdge int) error {
	full, err := os.CreateTemp(filepath.Dir(dst), ".raw-*.jpg")
	if err != nil {
		return err
	}
	full.Close()
	defer os.Remove(full.Name())
	if err := extractRawPreview(mediaPath, full.Name()); err != nil {
		return err
	}
	return ffmpegFrame(full.Name(), dst, 0, maxEdge)
}

// extractRawPreview writes the RAW's largest embedded JPEG to dst. PreviewImage
// is the full-size preview on Canon CR2; JpgFromRaw is the fallback name some
// bodies use. exiftool -b writes the binary tag to stdout; an empty result
// means the tag was absent, so try the next one.
func extractRawPreview(src, dst string) error {
	for _, tag := range []string{"-PreviewImage", "-JpgFromRaw"} {
		out, err := exec.Command("exiftool", "-b", tag, src).Output()
		if err == nil && len(out) > 0 {
			return os.WriteFile(dst, out, 0o644)
		}
	}
	return fmt.Errorf("no embedded JPEG preview in %s", filepath.Base(src))
}

// renderHeifFull decodes a HEIC/HEIF to a full-resolution JPEG (no
// downscale) for the convert-download. heif-convert emits the full primary
// image directly, honoring the grid and EXIF rotation. heif-thumbnailer only
// produces sized output, so when it is the only tool available we fall back to
// a large max edge — a degraded full-res that is still a usable download.
func renderHeifFull(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".jpegfull-*.jpg")
	if err != nil {
		return err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())

	if haveHeifConvert() {
		if out, err := exec.Command("heif-convert", "-q", "90",
			src, tmp.Name()).CombinedOutput(); err != nil {
			return fmt.Errorf("heif-convert: %v: %s", err, out)
		}
	} else {
		// heif-thumbnailer requires a size; 8192 covers current phone
		// sensors without upscaling smaller images.
		if err := renderHeif(src, tmp.Name(), 8192); err != nil {
			return err
		}
	}
	return os.Rename(tmp.Name(), dst)
}

// ffmpegFrame extracts one frame (optionally seeking to t) scaled so
// its width is at most maxEdge.
func ffmpegFrame(src, dst string, t float64, maxEdge int) error {
	return ffmpegFrameMap(src, dst, t, maxEdge, "")
}

// ffmpegFrameMap is ffmpegFrame with the input stream chosen by mapSpec
// (an ffmpeg -map specifier such as "0:v:0"); empty leaves ffmpeg's own
// default stream selection.
func ffmpegFrameMap(src, dst string, t float64, maxEdge int, mapSpec string) error {
	args := []string{"-v", "error"}
	if t > 0 {
		args = append(args, "-ss", strconv.FormatFloat(t, 'f', -1, 64))
	}
	args = append(args, "-i", src)
	if mapSpec != "" {
		args = append(args, "-map", mapSpec)
	}
	args = append(args,
		"-frames:v", "1",
		// Fit inside a maxEdge box without ever upscaling. min() on both
		// axes is what keeps a small source at its own size, and
		// force_original_aspect_ratio=decrease is what makes maxEdge mean
		// the *long* edge: the filter used to cap width alone, so a
		// portrait render came back a third taller than its tier claimed
		// (a 3000x4000 at "2048" was 2048x2730) and the /full ceiling
		// would have passed a 6000x8000 RAW through at the full 48 MP it
		// exists to refuse. force_divisible_by keeps the even dimensions
		// the bare -2 used to guarantee.
		"-vf", fmt.Sprintf(
			"scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2",
			maxEdge, maxEdge),
		"-q:v", "4",
		"-y", "-f", "image2", dst,
	)
	goroutinesBefore := runtime.NumGoroutine()
	execStart := time.Now()
	out, err := exec.Command("ffmpeg", args...).CombinedOutput()
	execMs := time.Since(execStart).Milliseconds()
	logStart := time.Now()
	slog.Info("nav-trace ffmpegFrame", "max_edge", maxEdge, "exec_ms", execMs,
		"goroutines_before", goroutinesBefore, "goroutines_after", runtime.NumGoroutine())
	slog.Info("nav-trace ffmpegFrame log call", "log_call_ms", time.Since(logStart).Milliseconds())
	if err != nil {
		return fmt.Errorf("ffmpeg: %v: %s", err, out)
	}
	return nil
}

// noEmbeddedArtwork reports an audio file whose scan found no embedded
// picture (db.AudioMeta.HasCover, only ever set when true). Like
// noVideoStream it applies only once metadata has been extracted, which
// Duration marks: a file still pending has not been probed and must still be
// tried.
func noEmbeddedArtwork(rec *search.Result) bool {
	return rec.Duration != nil && !rec.HasCover
}

// noVideoStream reports a video-kind file whose scan found no video stream:
// a container (often .mkv) holding only audio. Only once metadata has been
// extracted, which Duration marks: a file still pending has no codec
// recorded yet either, and must still be tried. Such a file has nothing to
// render a frame from, so a poster is possible only from an embedded cover
// (serveImage checks CoverStream separately) and a hover slideshow never.
func noVideoStream(rec *search.Result) bool {
	return rec.Duration != nil && rec.VideoCodec == nil
}
