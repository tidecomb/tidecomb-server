// Package thumbembed writes a video's thumbnail frame into the file
// itself, as a real embedded cover-art stream (disposition
// attached_pic) — the scan-time backfill for a video that has no such
// stream at all, gated by the embed_default_thumbnail library setting,
// and the write half of the manual "set this as the thumbnail" action.
//
// It exists as its own package, rather than living on *Server, for the
// same reason internal/dateset does: internal/scan cannot import
// internal/server, and this needs to be reachable from both the scan
// pass (internal/scan/metadata.go) that calls it and the server handler
// that will.
//
// The cover is written as a tag, by kid3 on a copy that is then renamed over
// the original (writeCovers says why not by a remux), so nothing else in the
// file changes and nothing at all does unless the whole write succeeds.
package thumbembed

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// maxEdge is the resolution the embedded frame is captured at — the
// largest /thumb tier (internal/server/media.go's thumbSizes) — so every
// smaller tier can be served from this one embedded cover forever after,
// with no fallback to a real decode ever needed again for the file.
const maxEdge = 640

// ErrUnsupportedContainer reports a container this package must not
// rewrite. A sentinel because callers need to tell "this file can never
// take a cover" (permanent — do not retry, and do not count it as a
// failure worth reporting on every scan) apart from "the write did not
// land this time" (transient — retry). Same shape and the same reasoning
// as subwrite.ErrUnsupportedContainer.
var ErrUnsupportedContainer = errors.New("thumbembed: only MP4-family files can carry an embedded cover")

// mp4Exts are the containers this package may rewrite.
//
// ⚠️ Deliberately *not* the same set as internal/scan's own mp4Exts and
// internal/subwrite's copy, despite starting out identical — see the
// .mov exclusion below. internal/scan/mp4exts_shared_test.go's
// TestMP4ExtsMatchSubwrite encodes this package's set as a documented
// divergence rather than requiring the three-way match it used to.
//
// ⚠️ The guard is not only about cover art support in the abstract. It
// started out being about **remux.MuxFormat**, which returns "mp4" for
// every extension except .mov — so handing this package a .mkv did not
// produce a Matroska file with a cover, it produced an **MP4 carrying a
// .mkv filename**. Verified: format_name went "matroska,webm" →
// "mov,mp4,m4a,3gp,3g2,mj2" while the name on disk never changed. Every
// tool that sniffs by extension is then lied to, and any stream MP4
// cannot carry is dropped or fails the copy.
//
// So an unknown container must fail closed. Supporting Matroska properly
// means a real muxer choice in remux plus cover-art-as-attachment on both
// the write and the probe side (mediainfo.Tech.CoverStreamIndex cannot
// name an attachment). That is its own piece of work; refusing is the fix.
//
// ⚠️ .mov is excluded for an unrelated, second reason, found while fixing
// the rotation crop bug above: remux.MuxFormat picks the "mov" muxer
// flavor for a .mov destination (reasonably — QuickTime's own flavor,
// meant to preserve QuickTime-specific tracks better than the plain "mp4"
// flavor would), but ffmpeg's "mov" flavor silently drops any stream
// flagged disposition=attached_pic from the finished file — verified
// across codecs and bit depths (8-bit h264, 10-bit h264, hevc all
// reproduce it), so this is not a rotation, HEVC, or 10-bit issue. The
// "mp4" flavor *can* carry attached_pic, but a real iPhone .mov commonly
// carries Apple-only companion tracks (spatial audio, HDR/metadata
// tracks reported as codec "none") that the "mp4" flavor refuses
// outright ("codec not currently supported in container"), so switching
// flavors for .mov would mean silently dropping those tracks from the
// user's file on every pick — not something to do without a real
// decision. Apply's own re-probe already caught this safely (it returns
// "embed appeared to succeed but no cover stream was found on re-probe"
// rather than reporting false success), so no file was ever corrupted;
// this exclusion just turns that into a clear, upfront refusal instead of
// a confusing failure after the write. Revisit if a way to keep every
// track *and* the cover is designed — that is its own piece of work too.
var mp4Exts = map[string]bool{
	".m4a": true, ".m4b": true, ".m4v": true, ".mp4": true,
}

// Available reports whether ffmpeg can be found on PATH.
func Available() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// Supported reports whether path is a container this package may rewrite.
// By extension, matching how the rest of the scan classifies files
// (internal/scan's extsByKind) and because it must answer before anything
// opens the file.
func Supported(path string) bool {
	return mp4Exts[strings.ToLower(filepath.Ext(path))]
}

// ShouldEmbed decides whether a video file with no existing embedded
// cover should have the library's default-offset frame written into it
// during a scan, given the library's opt-in embed_default_thumbnail
// setting. Video only — there is no frame to embed for photo/audio, and
// unlike dateset.ShouldBackfill there is no global layer to resolve
// against, only this one per-library switch: a scan must never rewrite a
// user's media file without it being turned on for that library.
//
// The container check is here, rather than left to Apply's own guard, so
// an .mkv (or, now, .mov — see mp4Exts) file is silently skipped instead
// of reporting the same permanent failure for every file on every scan.
// The embed-failure counter exists for conditions worth retrying; this
// one never changes.
func ShouldEmbed(kind config.MediaType, libSetting bool, path string) bool {
	return kind == config.MediaTypeVideo && libSetting && Supported(path)
}

// Rect is a crop rectangle expressed as fractions (0..1) of the source
// frame's own width and height, X,Y being the top-left corner. Never
// pixels: the browser may be scrubbing an HLS transcode at a resolution
// that has nothing to do with the file's own
// (internal/server/hlsstream.go), so a pixel rect measured client-side
// would be meaningless here. Apply maps this onto the real dimensions it
// probes for itself.
type Rect struct {
	X, Y, W, H float64
}

// Options describes one embed write.
type Options struct {
	// OffsetSeconds is where in the timeline the frame is grabbed. A seek
	// past the end of the file falls back to the first frame.
	OffsetSeconds float64

	// Crop, when set, is applied to the frame at its native resolution
	// before scaling — never to an already-downscaled render — and the
	// crop is then scaled so its long edge lands on exactly maxEdge,
	// upscaling if the crop is smaller. Both are load-bearing: cropping
	// after the existing fit-inside-640 downscale can leave a long edge
	// under maxEdge (a 4:3 crop of a 640x360 fitted frame is 480x360, long
	// edge 360), which renderEmbeddedCover then silently rejects at the
	// tier the detail and grid views actually request. nil means the full
	// frame, which keeps today's fit-inside-maxEdge, never-upscale
	// behavior exactly as it was before the picker existed.
	Crop *Rect
}

// Apply extracts a frame from abs and embeds it as the file's first cover,
// replacing the one it has. It returns the cover's stream index as a probe of
// the written file reports it.
func Apply(ctx context.Context, abs string, opts Options) (streamIndex int, err error) {
	// Before anything is extracted, let alone written.
	if !Supported(abs) {
		return 0, fmt.Errorf("%w: %s — convert it to .mp4 first (tidecomb convert)",
			ErrUnsupportedContainer, filepath.Ext(abs))
	}

	if !tagwrite.Available() {
		return 0, errors.New("embedding a cover needs kid3-cli, which is not available on the server")
	}

	// Width/Height (the real track's, never the cover's — mediainfo.Tech's
	// own doc comment) is the native resolution a crop rect is measured
	// against, per findings 4 and 5.
	tech, err := mediainfo.Probe(abs)
	if err != nil {
		return 0, fmt.Errorf("probing before embed: %w", err)
	}
	cropW, cropH := cropDims(tech)

	frame, err := os.CreateTemp("", "thumbembed-*.jpg")
	if err != nil {
		return 0, err
	}
	frameName := frame.Name()
	frame.Close()
	defer os.Remove(frameName)

	if err := extractFrameWithFallback(ctx, abs, frameName, opts.OffsetSeconds, opts.Crop, cropW, cropH); err != nil {
		return 0, err
	}

	jpeg, err := os.ReadFile(frameName)
	if err != nil {
		return 0, err
	}
	covers, err := mp4tags.Covers(abs)
	if err != nil {
		return 0, fmt.Errorf("reading the current cover: %w", err)
	}
	if len(covers) == 0 {
		covers = make([][]byte, 1)
	}
	covers[0] = jpeg
	var stream int
	if err := writeCovers(abs, covers, func(tmp string) error {
		got, err := mediainfo.Probe(tmp)
		if err != nil {
			return fmt.Errorf("probing the embed before committing it: %w", err)
		}
		if got.CoverStreamIndex == nil {
			return errors.New("embed appeared to succeed but no cover stream was found")
		}
		stream = *got.CoverStreamIndex
		return nil
	}); err != nil {
		return 0, err
	}
	return stream, nil
}

// Preview renders the exact frame Apply would embed for offsetSeconds and
// crop, without writing anything to abs — the read-only counterpart used
// to let a caller confirm a pick before committing to it. It shares
// cropDims and extractFrameWithFallback with Apply, so the bytes it
// returns are exactly what a subsequent Apply call with the same
// arguments would embed: same rotation-aware crop math, same past-the-end
// fallback to the first frame, same JPEG encode.
//
// Exists because the browser's own playback is not always trustworthy for
// picking a frame: under the HLS transcode fallback
// (internal/server/hlsstream.go), the browser is seeking a re-encoded
// copy with its own keyframes, which can land a frame or two away from
// what `-ss offsetSeconds` grabs from the original file — most visible
// right around a cut. Rendering the real thing lets a person catch that
// by looking, rather than the code trying to detect it.
func Preview(ctx context.Context, abs string, offsetSeconds float64, crop *Rect) ([]byte, error) {
	if !Supported(abs) {
		return nil, fmt.Errorf("%w: %s — convert it to .mp4 first (tidecomb convert)",
			ErrUnsupportedContainer, filepath.Ext(abs))
	}
	tech, err := mediainfo.Probe(abs)
	if err != nil {
		return nil, fmt.Errorf("probing before preview: %w", err)
	}
	cropW, cropH := cropDims(tech)

	// Unlike Apply's temp (which must share a filesystem with abs for the
	// atomic rename remux.Run commits by), this one is never renamed
	// anywhere — it is read back and removed. The system temp dir, not
	// abs's own directory, is deliberate: a preview only ever reads abs,
	// and creating a temp file beside it would require write access to
	// the library directory for a request that has no other reason to
	// need any — exactly the property TestThumbnailPreviewDoesNotRequire
	// AWritableMount checks for.
	frame, err := os.CreateTemp("", "thumbpreview-*.jpg")
	if err != nil {
		return nil, err
	}
	frameName := frame.Name()
	frame.Close()
	defer os.Remove(frameName)

	if err := extractFrameWithFallback(ctx, abs, frameName, offsetSeconds, crop, cropW, cropH); err != nil {
		return nil, err
	}
	return os.ReadFile(frameName)
}

// cropDims is the frame's dimensions the way ffmpeg's own decoder actually
// hands them to the `-vf` graph, not the coded (sensor) dimensions ffprobe
// reports: ffmpeg auto-applies a "Display Matrix" rotation before any
// filter runs, the same behaviour the crop-less branch in extractFrame
// already relies on via dynamic iw/ih. A ±90/±270 rotation — every
// portrait phone video — swaps width and height between the two. Getting
// this wrong is exactly what broke picking a thumbnail on a portrait
// iPhone clip: the crop filter was handed literal pixel bounds sized
// against the coded (landscape) frame while ffmpeg fed it an
// already-rotated (portrait) one, so a portrait-shaped crop rect became a
// crop request wider than the frame it was actually cropping — verified
// against a real 1920x1080-coded, rotation=-90 iPhone .mov.
func cropDims(tech *mediainfo.Tech) (w, h int) {
	w, h = tech.Width, tech.Height
	if tech.Rotation%180 != 0 {
		w, h = h, w
	}
	return w, h
}

// extractFrameWithFallback is extractFrame plus the past-the-end fallback
// both Apply and Preview need: a seek past a clip shorter than the
// requested offset (ordinary for phone-shot videos) falls back to the
// first frame, same as the live thumbnail path
// (internal/server/media.go's renderTimeBasedFrame).
func extractFrameWithFallback(ctx context.Context, abs, dst string, offsetSeconds float64, crop *Rect, cropW, cropH int) error {
	if err := extractFrame(ctx, abs, dst, offsetSeconds, crop, cropW, cropH); err != nil {
		if offsetSeconds <= 0 {
			return err
		}
		if err := extractFrame(ctx, abs, dst, 0, crop, cropW, cropH); err != nil {
			return err
		}
	}
	return nil
}

// extractFrame renders one JPEG frame from src at t (seconds).
//
// With crop nil, the frame is capped to maxEdge on its long edge without
// ever upscaling — the same scale filter internal/server/media.go's
// ffmpegFrame uses, duplicated here rather than shared because
// internal/scan (thumbembed's only caller before the picker) cannot import
// internal/server.
//
// With crop set, cropGeometry maps it onto srcW/srcH (the file's native
// resolution, probed by the caller — never an already-downscaled render)
// and the result is scaled to land exactly maxEdge on its long edge,
// upscaling if needed (findings 4 and 5): the crop happens first, at full
// resolution, precisely so the scale that follows is the only resizing
// step and its output size is exact rather than "at most".
func extractFrame(ctx context.Context, src, dst string, t float64, crop *Rect, srcW, srcH int) error {
	args := []string{"-v", "error"}
	if t > 0 {
		args = append(args, "-ss", strconv.FormatFloat(t, 'f', -1, 64))
	}
	var vf string
	if crop == nil {
		vf = fmt.Sprintf(
			"scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2",
			maxEdge, maxEdge)
	} else {
		cx, cy, cw, ch := cropGeometry(srcW, srcH, *crop)
		outW, outH := scaleToLongEdge(cw, ch, maxEdge)
		vf = fmt.Sprintf("crop=%d:%d:%d:%d,scale=%d:%d", cw, ch, cx, cy, outW, outH)
	}
	args = append(args,
		"-i", src,
		"-frames:v", "1",
		"-vf", vf,
		"-q:v", "4",
		"-y", "-f", "image2", dst,
	)
	if out, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg: %v: %s", err, out)
	}
	return nil
}

// cropGeometry maps a normalised Rect onto a srcW x srcH frame, returning
// ffmpeg crop-filter pixel geometry (x, y, w, h). Clamped defensively to
// stay inside the frame and never collapse to zero — the server handler
// validates the rect is within 0..1 with non-zero extent before it ever
// reaches here, but rounding four independent fractions to pixels can
// still walk one edge past the frame by a pixel, and this is cheap
// insurance against handing ffmpeg a crop it would simply reject.
func cropGeometry(srcW, srcH int, r Rect) (x, y, w, h int) {
	x = clampInt(int(r.X*float64(srcW)+0.5), 0, srcW-1)
	y = clampInt(int(r.Y*float64(srcH)+0.5), 0, srcH-1)
	w = clampInt(int(r.W*float64(srcW)+0.5), 1, srcW-x)
	h = clampInt(int(r.H*float64(srcH)+0.5), 1, srcH-y)
	return x, y, w, h
}

// scaleToLongEdge returns the output size for a w x h rectangle scaled so
// its long edge lands on exactly edge, upscaling if w and h are both
// already smaller — the deliberate exception to the never-upscale rule
// that a user-chosen crop earns (finding 5): a cropped cover silently
// falling below the tier renderEmbeddedCover requires is worse than one
// that is a little soft. The short edge is rounded to an even number,
// which yuvj420p (the mjpeg encoder's pixel format) requires; the long
// edge is exactly edge, already even by construction (see maxEdge's
// callers).
func scaleToLongEdge(w, h, edge int) (outW, outH int) {
	if w <= 0 || h <= 0 {
		return edge, edge
	}
	if w >= h {
		outW = edge
		outH = evenRound(float64(h) * float64(edge) / float64(w))
	} else {
		outH = edge
		outW = evenRound(float64(w) * float64(edge) / float64(h))
	}
	return outW, outH
}

// evenRound rounds v to the nearest even integer of at least 2, so the
// dimension it produces is always valid for a chroma-subsampled encode.
func evenRound(v float64) int {
	n := int(v + 0.5)
	if n%2 != 0 {
		n++
	}
	if n < 2 {
		n = 2
	}
	return n
}

func clampInt(v, lo, hi int) int {
	if hi < lo {
		hi = lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
