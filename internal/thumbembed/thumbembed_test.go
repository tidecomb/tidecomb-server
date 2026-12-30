package thumbembed

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

func requireFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}
}

func TestShouldEmbed(t *testing.T) {
	if ShouldEmbed(config.MediaTypeVideo, false, "clip.mp4") {
		t.Error("off by default: a video with the library setting off should not embed")
	}
	if !ShouldEmbed(config.MediaTypeVideo, true, "clip.mp4") {
		t.Error("a video with the library setting on should embed")
	}
	if ShouldEmbed(config.MediaTypePhoto, true, "still.jpg") {
		t.Error("a photo has no frame to grab — should never embed regardless of the setting")
	}
	if ShouldEmbed(config.MediaTypeAudio, true, "track.m4a") {
		t.Error("audio has no video frame to grab — should never embed regardless of the setting")
	}
	// The container gate. A .mkv must be skipped silently rather than
	// attempted-and-reported, because the condition is permanent.
	if ShouldEmbed(config.MediaTypeVideo, true, "clip.mkv") {
		t.Error("Matroska cannot carry attached_pic — it must never be attempted")
	}
	if ShouldEmbed(config.MediaTypeVideo, true, "clip.webm") {
		t.Error("WebM cannot carry attached_pic — it must never be attempted")
	}
	if !ShouldEmbed(config.MediaTypeVideo, true, "CLIP.MP4") {
		t.Error("the extension check must be case-insensitive")
	}
	// .mov is excluded on its own, unrelated reason: ffmpeg's "mov" muxer
	// flavor silently drops a disposition=attached_pic stream — see
	// mp4Exts's doc comment. Case-insensitively, like every other check
	// here.
	if ShouldEmbed(config.MediaTypeVideo, true, "clip.mov") {
		t.Error("a .mov file must never be attempted — the mov muxer flavor cannot carry the cover")
	}
	if ShouldEmbed(config.MediaTypeVideo, true, "CLIP.MOV") {
		t.Error("the .mov exclusion must be case-insensitive too")
	}
	if ShouldEmbed(config.MediaTypeVideo, true, "clip.weirdnewthing") {
		t.Error("an unknown container must fail closed, not be attempted")
	}
}

// TestApplyEmbedsARealCover proves the whole write end-to-end: a
// synthesized clip with no cover gains one after Apply, at the
// requested offset, discoverable by an ordinary re-probe — exactly the
// contract internal/scan/metadata.go's hook depends on.
func TestApplyEmbedsARealCover(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=640x480:rate=15:duration=3",
		"-c:v", "libx264", "-y", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}

	before, err := mediainfo.Probe(src)
	if err != nil {
		t.Fatalf("probing before embed: %v", err)
	}
	if before.CoverStreamIndex != nil {
		t.Fatalf("synthesized clip already has a cover stream at %d — fixture is wrong", *before.CoverStreamIndex)
	}

	idx, err := Apply(context.Background(), src, Options{OffsetSeconds: 1.5})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	after, err := mediainfo.Probe(src)
	if err != nil {
		t.Fatalf("probing after embed: %v", err)
	}
	if after.CoverStreamIndex == nil {
		t.Fatal("no cover stream found after Apply")
	}
	if *after.CoverStreamIndex != idx {
		t.Errorf("Apply returned index %d, re-probe found %d", idx, *after.CoverStreamIndex)
	}
	// The real video track must survive the remux untouched.
	if after.VideoCodec != before.VideoCodec || after.Width != before.Width || after.Height != before.Height {
		t.Errorf("the original video stream changed: before %+v, after %+v", before, after)
	}
}

// TestApplyFallsBackToFirstFrame covers the same short-clip edge case the
// live thumbnail path handles: an offset past the end of a short clip
// still produces a cover, from the first frame instead of failing.
func TestApplyFallsBackToFirstFrame(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "short.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=15:duration=1",
		"-c:v", "libx264", "-y", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
	// Well past the 1-second clip, as the 5s default would be.
	if _, err := Apply(context.Background(), src, Options{OffsetSeconds: 30}); err != nil {
		t.Fatalf("Apply on a clip shorter than the offset should fall back, not fail: %v", err)
	}
}

// TestApplyFailsCleanlyOnAnUnwritableMount is the failure path
// internal/scan/metadata.go's hook depends on: a write that cannot land
// must return an error (so the extraction records embedAttempted with a
// reason and retries the file next scan) rather than corrupting the
// original or hanging.
func TestApplyFailsCleanlyOnAnUnwritableMount(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=15:duration=2",
		"-c:v", "libx264", "-y", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
	before, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	// remux.Run's temp file lands beside the destination, so making the
	// directory read-only (not the file itself — a file's own mode bits
	// don't govern rename/create, only the directory's do) is what makes
	// the write fail.
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })

	if _, err := Apply(context.Background(), src, Options{OffsetSeconds: 1}); err == nil {
		t.Fatal("Apply on an unwritable directory should fail, not silently succeed")
	}

	os.Chmod(dir, 0o755)
	after, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("the original file must be untouched after a failed embed")
	}
}

// synthClip writes a short h264 clip at path, faststart-clean, so a test
// that checks atom order is measuring what Apply did rather than what the
// fixture arrived as.
func synthClip(t *testing.T, path string, args ...string) {
	t.Helper()
	cmd := append([]string{"-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=640x480:rate=15:duration=2"}, args...)
	cmd = append(cmd, "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", path)
	if out, err := exec.Command("ffmpeg", cmd...).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
}

// topLevelAtoms lists an MP4's top-level boxes in file order. Enough of a
// parser to answer one question — did moov land before mdat — without
// pulling in a dependency for it.
func topLevelAtoms(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for pos := int64(0); pos < info.Size(); {
		var hdr [8]byte
		if _, err := f.ReadAt(hdr[:], pos); err != nil {
			break
		}
		size := int64(binary.BigEndian.Uint32(hdr[:4]))
		out = append(out, string(hdr[4:8]))
		if size < 8 {
			// 0 means "to end of file", 1 means a 64-bit size follows.
			// Neither is worth decoding here: both end the walk.
			break
		}
		pos += size
	}
	return out
}

// indexOf reports where name sits in atoms, or -1.
func indexOf(atoms []string, name string) int {
	for i, a := range atoms {
		if a == name {
			return i
		}
	}
	return -1
}

// coverStreams lists every video stream flagged attached_pic, as
// "WIDTHxHEIGHT". The count is the interesting part: there must be
// exactly one after any number of writes.
func coverStreams(t *testing.T, path string) []string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error",
		"-select_streams", "v",
		"-show_entries", "stream=width,height:stream_disposition=attached_pic",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var covers []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(strings.TrimSpace(line), ",")
		if len(f) < 3 || f[2] != "1" {
			continue
		}
		covers = append(covers, f[0]+"x"+f[1])
	}
	return covers
}

// videoStreamCount counts every video-type stream, cover art included.
// It is what catches a write that appends beside the cover instead of
// replacing it, and what catches a container quietly accumulating them.
func videoStreamCount(t *testing.T, path string) int {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error",
		"-select_streams", "v", "-show_entries", "stream=index",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

// TestApplyKeepsMoovBeforeMdat covers the faststart regression. ffmpeg's
// mov muxer writes moov *after* mdat by default, which leaves the browser
// unable to seek a file the scan just rewrote — internal/chapterwrite hit
// this first and fixed it with -movflags +faststart; the embed path did
// not inherit the lesson. Measured before the fix: input moov@32,
// output moov@72549, i.e. last.
func TestApplyKeepsMoovBeforeMdat(t *testing.T) {
	requireFFmpeg(t)
	src := filepath.Join(t.TempDir(), "clip.mp4")
	synthClip(t, src, "-movflags", "+faststart")

	before := topLevelAtoms(t, src)
	if indexOf(before, "moov") > indexOf(before, "mdat") {
		t.Skipf("fixture is not faststart-clean (%v) — this ffmpeg ignores +faststart", before)
	}

	if _, err := Apply(context.Background(), src, Options{OffsetSeconds: 1}); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	after := topLevelAtoms(t, src)
	moov, mdat := indexOf(after, "moov"), indexOf(after, "mdat")
	if moov < 0 || mdat < 0 {
		t.Fatalf("expected both moov and mdat after the embed, got %v", after)
	}
	if moov > mdat {
		t.Errorf("moov must precede mdat so the file stays seekable over HTTP range requests; got %v", after)
	}
}

// A second pick replaces the first; it does not land beside it.
func TestApplyReplacesAnExistingCover(t *testing.T) {
	requireFFmpeg(t)
	src := filepath.Join(t.TempDir(), "clip.mp4")
	// 640x480 at 15fps: testsrc's frames differ over time, so the first
	// and second picks are genuinely different images.
	synthClip(t, src)

	if _, err := Apply(context.Background(), src, Options{OffsetSeconds: 0.2}); err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	if n := videoStreamCount(t, src); n != 2 {
		t.Fatalf("after one embed: %d video streams, want 2 (the track and its cover)", n)
	}

	second, err := Apply(context.Background(), src, Options{
		OffsetSeconds: 1.5,
	})
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}

	if n := videoStreamCount(t, src); n != 2 {
		t.Errorf("after replacing: %d video streams, want 2 — the old cover must be dropped, not left beside the new one", n)
	}
	if covers := coverStreams(t, src); len(covers) != 1 {
		t.Errorf("want exactly one attached_pic stream after replacing, got %d: %v", len(covers), covers)
	}
	// The returned index must name the surviving cover: the scan stores it.
	tech, err := mediainfo.Probe(src)
	if err != nil {
		t.Fatal(err)
	}
	if tech.CoverStreamIndex == nil {
		t.Fatal("no cover stream after replacing")
	}
	if *tech.CoverStreamIndex != second {
		t.Errorf("Apply returned index %d, re-probe found %d", second, *tech.CoverStreamIndex)
	}

	if _, err := Apply(context.Background(), src, Options{
		OffsetSeconds: 1.9,
	}); err != nil {
		t.Fatalf("third Apply: %v", err)
	}
	if covers := coverStreams(t, src); len(covers) != 1 {
		t.Errorf("after a third pick: want one attached_pic stream, got %d: %v", len(covers), covers)
	}
}

// TestApplyRefusesMatroskaWithoutTouchingTheFile is the corruption fix.
//
// remux.MuxFormat returns "mp4" for every extension except .mov, so this
// path did not write a Matroska file with a cover — it wrote an **MP4
// carrying a .mkv filename**, silently. Verified through this very code:
// format_name went "matroska,webm" -> "mov,mp4,m4a,3gp,3g2,mj2" while the
// name on disk never changed. Every tool that sniffs by extension is then
// lied to, and any stream MP4 cannot carry is dropped or fails the copy.
//
// The contract now is that this never reaches ffmpeg at all, and the bytes
// are provably untouched.
func TestApplyRefusesMatroskaWithoutTouchingTheFile(t *testing.T) {
	requireFFmpeg(t)
	src := filepath.Join(t.TempDir(), "clip.mkv")
	synthClip(t, src)

	before, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	streamsBefore := videoStreamCount(t, src)

	_, err = Apply(context.Background(), src, Options{OffsetSeconds: 1})
	if err == nil {
		t.Fatal("Apply on a .mkv must be refused — remux would mux it as MP4 under its own name")
	}
	if !errors.Is(err, ErrUnsupportedContainer) {
		t.Errorf("want ErrUnsupportedContainer so callers can tell permanent from transient; got %v", err)
	}

	after, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("a refused embed must leave the file byte-identical; the .mkv was rewritten")
	}
	if n := videoStreamCount(t, src); n != streamsBefore {
		t.Errorf("video streams went %d -> %d; a refused embed must append nothing", streamsBefore, n)
	}
	// The container itself must still be Matroska. This is the assertion
	// that actually caught the bug, since the byte compare above would
	// also pass for a write that never ran.
	out, err := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "format=format_name", "-of", "csv=p=0", src).Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "matroska") {
		t.Errorf("container is now %q — the .mkv was remuxed to MP4 under its own name", strings.TrimSpace(string(out)))
	}
}

// TestApplyRefusesMovWithoutTouchingTheFile is the second, unrelated
// reason .mov joined the refusal list: ffmpeg's "mov" muxer flavor exits
// 0 while silently dropping the newly-mapped attached_pic stream — a
// "successful" process that produced the wrong file, verified across
// codecs (h264, hevc) and bit depths — see mp4Exts's doc comment. Before
// the exclusion (and before Fixup was made to gate the commit, see
// Apply's own comment on that), this silently rewrote a real device
// file with a re-muxed, cover-less copy while still reporting an error
// to the caller.
func TestApplyRefusesMovWithoutTouchingTheFile(t *testing.T) {
	requireFFmpeg(t)
	src := filepath.Join(t.TempDir(), "clip.mov")
	synthClip(t, src)

	before, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	_, err = Apply(context.Background(), src, Options{OffsetSeconds: 0.5})
	if err == nil {
		t.Fatal("Apply on a .mov must be refused — the mov muxer flavor cannot carry the cover")
	}
	if !errors.Is(err, ErrUnsupportedContainer) {
		t.Errorf("want ErrUnsupportedContainer so callers can tell permanent from transient; got %v", err)
	}

	after, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("a refused embed must leave the file byte-identical")
	}
}

// TestCropGeometryClampsToTheFrame is the insurance cropGeometry exists
// for: rounding four independent fractions to pixels can walk an edge past
// the frame by a rounding error even when the caller's rect was validated
// as within 0..1 — this must never hand ffmpeg a crop it would reject.
func TestCropGeometryClampsToTheFrame(t *testing.T) {
	x, y, w, h := cropGeometry(640, 480, Rect{X: 0, Y: 0, W: 1, H: 1})
	if x != 0 || y != 0 || w != 640 || h != 480 {
		t.Errorf("full-frame rect should map to the whole source, got x=%d y=%d w=%d h=%d", x, y, w, h)
	}

	// A rect flush against the far edge must not extend past it, even
	// though 0.5+0.5 == 1.0 exactly — the concern is rounding, not this
	// particular case, but it is the shape a picker's default centred crop
	// takes.
	x, y, w, h = cropGeometry(641, 481, Rect{X: 0.5, Y: 0.5, W: 0.5, H: 0.5})
	if x+w > 641 || y+h > 481 {
		t.Errorf("crop extends past the frame: x=%d w=%d (max 641), y=%d h=%d (max 481)", x, w, y, h)
	}
}

// TestScaleToLongEdgeUpscalesAndRounds covers finding 5's contract
// directly: the long edge lands on exactly the requested value, upscaling
// permitted, and the short edge comes back even (yuvj420p, the mjpeg
// encoder's pixel format, cannot encode an odd dimension).
func TestScaleToLongEdgeUpscalesAndRounds(t *testing.T) {
	// A 320x480 crop (smaller than 640 on both edges) must upscale rather
	// than stay small — the deliberate exception to the never-upscale rule.
	w, h := scaleToLongEdge(320, 480, 640)
	if h != 640 {
		t.Errorf("long edge (height) = %d, want exactly 640", h)
	}
	if w%2 != 0 {
		t.Errorf("short edge %d is odd; yuvj420p requires even dimensions", w)
	}
	if w <= 320 {
		t.Errorf("width %d did not upscale from the 320 crop", w)
	}

	// A landscape crop already larger than the tier must downscale, same
	// exactness on the long edge.
	w, h = scaleToLongEdge(1920, 1080, 640)
	if w != 640 {
		t.Errorf("long edge (width) = %d, want exactly 640", w)
	}
	if h%2 != 0 {
		t.Errorf("short edge %d is odd", h)
	}
}

// TestApplyWithoutCropNeverUpscales pins down the "nil means the full
// frame, unchanged behavior" half of Options.Crop's contract: a source
// smaller than maxEdge stays at its own size rather than being stretched
// up to it, exactly as thumbembed behaved before the picker existed.
func TestApplyWithoutCropNeverUpscales(t *testing.T) {
	requireFFmpeg(t)
	src := filepath.Join(t.TempDir(), "small.mp4")
	synthClip(t, src, "-s", "320x240")

	if _, err := Apply(context.Background(), src, Options{OffsetSeconds: 0.5}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	covers := coverStreams(t, src)
	if len(covers) != 1 {
		t.Fatalf("want one cover stream, got %d: %v", len(covers), covers)
	}
	if covers[0] != "320x240" {
		t.Errorf("cover is %s, want 320x240 unchanged (no crop must never upscale)", covers[0])
	}
}

// TestApplyCropUpscalesToExactlyMaxEdgeOnLongEdge is finding 5 end to end:
// a crop taken from a fitted, already-downscaled frame can land under the
// 640 tier and be silently rejected by renderEmbeddedCover. The fix is to
// crop the *native*-resolution frame and then scale the crop itself up to
// exactly 640 on its long edge. A 640x480 source cropped to its left half
// (320x480, long edge 480) proves both halves: the crop came from the full
// 640-wide source (480 wide would be impossible from a 640x480 frame
// scaled down first) and the result is upscaled past its own native size.
func TestApplyCropUpscalesToExactlyMaxEdgeOnLongEdge(t *testing.T) {
	requireFFmpeg(t)
	src := filepath.Join(t.TempDir(), "clip.mp4")
	synthClip(t, src) // 640x480

	_, err := Apply(context.Background(), src, Options{
		OffsetSeconds: 0.5,
		Crop:          &Rect{X: 0, Y: 0, W: 0.5, H: 1},
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	covers := coverStreams(t, src)
	if len(covers) != 1 {
		t.Fatalf("want one cover stream, got %d: %v", len(covers), covers)
	}
	// scaleToLongEdge(320, 480, 640) — see its own unit test for the exact
	// arithmetic — lands on height 640 and an even width just above 426.
	if covers[0] != "428x640" {
		t.Errorf("cover is %s, want 428x640 (320x480 crop upscaled so its long edge is exactly 640)", covers[0])
	}
}

// synthRotatedClip builds a 640x480-coded clip (synthClip's usual shape)
// and remuxes it with a "Display Matrix" rotation of degrees baked in —
// exactly what an iPhone writes for a portrait recording instead of
// physically rotating the encoded pixels. `-display_rotation` on the
// *input* side of the remux is what actually lands a matrix in the
// output; passing it to the output is rejected as an input-only option.
// Verified against a real device file (rotation -90, HEVC, 1920x1080
// coded) before being reduced to this synthetic, cheap-to-run form.
func synthRotatedClip(t *testing.T, path string, degrees int) {
	t.Helper()
	base := filepath.Join(t.TempDir(), "base.mp4")
	synthClip(t, base)
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-display_rotation:v:0", strconv.Itoa(degrees), "-i", base,
		"-c", "copy", "-movflags", "+faststart", "-y", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing a rotated clip: %v: %s", err, out)
	}
}

// TestApplyCropOnARotatedPortraitClip is the regression test for the bug
// a real iPhone 17 Pro clip hit: cropping a portrait phone video failed
// with ffmpeg's "Invalid too big or non positive size for width '640' or
// height '270'" (this fixture's numbers; the field report was 1920/456
// against a 1920x1080-coded file). The crop rect here is exactly what the
// web picker's own default (centeredCrop in thumbnailpicker.tsx) computes
// for a portrait frame — full width, a reduced height band — which is
// what makes this the realistic case rather than a contrived one.
//
// Root cause: ffmpeg auto-applies the Display Matrix rotation before any
// `-vf` filter runs, so a 90°-rotated 640x480-coded source hands the
// crop filter a 480x640 frame — but cropGeometry was being handed the
// *coded* 640x480 from mediainfo.Probe, unaware of the swap. A crop rect
// sized for a 480-wide frame became "640 wide" against an input that is
// actually only 480 wide, which is over its full width and thus
// rejected outright.
func TestApplyCropOnARotatedPortraitClip(t *testing.T) {
	requireFFmpeg(t)
	src := filepath.Join(t.TempDir(), "portrait.mp4")
	synthRotatedClip(t, src, 90)

	// Sanity-check the fixture is what this test thinks it is before
	// trusting the assertions below: coded 640x480, rotation 90.
	tech, err := mediainfo.Probe(src)
	if err != nil {
		t.Fatalf("probing fixture: %v", err)
	}
	if tech.Width != 640 || tech.Height != 480 || tech.Rotation%180 == 0 {
		t.Fatalf("fixture is %dx%d rotation=%d — want 640x480 coded with a ±90/±270 rotation", tech.Width, tech.Height, tech.Rotation)
	}

	// The same shape thumbnailpicker.tsx's centeredCrop computes for a
	// portrait (480x640 displayed) frame: full width, a centred height
	// band sized to 4:3.
	_, err = Apply(context.Background(), src, Options{
		OffsetSeconds: 0.5,
		Crop:          &Rect{X: 0, Y: 0.21875, W: 1, H: 0.5625},
	})
	if err != nil {
		t.Fatalf("Apply: %v (a portrait crop must be measured against the rotated 480x640 display frame, not the coded 640x480)", err)
	}
	covers := coverStreams(t, src)
	if len(covers) != 1 {
		t.Fatalf("want one cover stream, got %d: %v", len(covers), covers)
	}
	// The crop is 480x360 in the frame's real (rotated) pixel space
	// (480 wide, 0.5625*640=360 tall); scaleToLongEdge(480, 360, 640)
	// lands on width 640, height 480.
	if covers[0] != "640x480" {
		t.Errorf("cover is %s, want 640x480", covers[0])
	}
}

// TestApplyTargetsCorrectStreamWithTwoRealVideoTracks is the tightening
// stage 1's close-out called for: "-c:v:1" was only ever the newly
// appended frame for a file with a single pre-existing video stream. A
// second real video track (multi-angle) would land the frame at v:2 while
// the hardcoded index still addressed v:1 — a real track — and re-encode
// it to mjpeg instead of touching the frame at all. Verified against a
// genuine two-video-track fixture: both original tracks must survive
// untouched, in their original codec, and only the appended stream may
// carry attached_pic.
func TestApplyTargetsCorrectStreamWithTwoRealVideoTracks(t *testing.T) {
	requireFFmpeg(t)
	src := filepath.Join(t.TempDir(), "multiangle.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=640x480:rate=15:duration=2",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=15:duration=2",
		"-map", "0:v", "-map", "1:v",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing a two-video-track clip: %v: %s", err, out)
	}
	if n := videoStreamCount(t, src); n != 2 {
		t.Skipf("fixture has %d video streams, want 2 — this ffmpeg may not support the two-input mapping used here", n)
	}

	if _, err := Apply(context.Background(), src, Options{OffsetSeconds: 0.5}); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	tracks := videoTrackDetails(t, src)
	if len(tracks) != 3 {
		t.Fatalf("want 3 video streams after the embed (2 originals + the new cover), got %d: %v", len(tracks), tracks)
	}
	if tracks[0].codec != "h264" || tracks[0].attachedPic || tracks[0].dims != "640x480" {
		t.Errorf("track 0 changed: %+v — the first real video track must survive untouched", tracks[0])
	}
	if tracks[1].codec != "h264" || tracks[1].attachedPic || tracks[1].dims != "320x240" {
		t.Errorf("track 1 changed: %+v — the second real video track must survive untouched, not be re-encoded to mjpeg", tracks[1])
	}
	if tracks[2].codec != "mjpeg" || !tracks[2].attachedPic {
		t.Errorf("track 2 is %+v, want the new mjpeg cover flagged attached_pic", tracks[2])
	}
}

// videoTrack is one video-type stream as ffprobe reports it, in file order.
type videoTrack struct {
	dims        string
	codec       string
	attachedPic bool
}

// videoTrackDetails lists every video-type stream's dimensions, codec and
// attached_pic flag, in stream order — enough to tell "the original track,
// untouched" apart from "a real track that got re-encoded to mjpeg by
// mistake", which a bare stream count cannot.
//
// ⚠️ ffprobe's csv writer emits requested fields in its own fixed internal
// schema order (codec_name, then width, then height, then disposition),
// not the order they are listed in -show_entries — verified against a real
// ffprobe rather than assumed.
func videoTrackDetails(t *testing.T, path string) []videoTrack {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error",
		"-select_streams", "v",
		"-show_entries", "stream=width,height,codec_name:stream_disposition=attached_pic",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var tracks []videoTrack
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(strings.TrimSpace(line), ",")
		if len(f) < 4 {
			continue
		}
		tracks = append(tracks, videoTrack{
			codec: f[0], dims: f[1] + "x" + f[2], attachedPic: f[3] == "1",
		})
	}
	return tracks
}

// A cover write changes the cover and nothing else in the file. Compared as
// everything exiftool and ffprobe can read, not as a list of tags to check: the
// remux this replaced lost ones nobody had listed.
func TestCoverWritesChangeNothingElse(t *testing.T) {
	requireFFmpeg(t)
	if _, err := exec.LookPath("exiftool"); err != nil || !tagwrite.Available() {
		t.Skip("needs exiftool and kid3-cli")
	}
	dir := t.TempDir()
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", name, err, out)
		}
		return string(out)
	}
	clip, meta, src := filepath.Join(dir, "clip.mp4"), filepath.Join(dir, "meta.txt"), filepath.Join(dir, "a.mp4")
	synthClip(t, clip)
	if err := os.WriteFile(meta, []byte(";FFMETADATA1\ntitle=Clip\ncreation_time=2020-03-04T05:06:07Z\n"+
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=1000\ntitle=One\n"+
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=1000\nEND=2000\ntitle=Two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("ffmpeg", "-v", "error", "-i", clip, "-i", meta, "-map", "0", "-map_metadata", "1", "-map_chapters", "1", "-c", "copy", src)
	run("kid3-cli", "-c", "set rating 80", "-c", "set CATALOGNUMBER 'CN1'", "-c", "set 'Made With' 'x'", src)
	run("exiftool", "-q", "-overwrite_original", "-api", "QuickTimeHandler=1", "-ItemList:BeatsPerMinute=120",
		"-ItemList:Description=D", "-ItemList:SortName=S", "-UserData:Make=Cam", "-UserData:Model=M", "-Keys:Make=Cam",
		"-Keys:GPSCoordinates=41.403380, 2.174030", "-XMP-xmp:CreateDate=2020:03:04 05:06:07", src)

	// Tags in any order, without the cover and what only describes the layout.
	read := func() string {
		t.Helper()
		var keep []string
		for _, line := range strings.Split(run("exiftool", "-G1", "-a", "-s", "-n", src), "\n") {
			if !regexp.MustCompile(`^\[(ExifTool|System|Composite)\]|CoverArt|MediaDataOffset`).MatchString(line) {
				keep = append(keep, line)
			}
		}
		slices.Sort(keep)
		return strings.Join(keep, "\n") +
			run("ffprobe", "-v", "error", "-show_entries", "stream=codec_name:stream_disposition=attached_pic:stream_tags", "-show_chapters", "-of", "csv", src) +
			run("ffmpeg", "-v", "error", "-i", src, "-map", "0:v:0", "-f", "framemd5", "-")
	}
	if _, err := Apply(context.Background(), src, Options{OffsetSeconds: 0.2}); err != nil {
		t.Fatal(err)
	}
	want := read()
	for _, tag := range []string{"CN1", "Made", "RatingPercent", "BeatsPerMinute", "SortName", "Model", "XMP", "GPSCoordinates", "2020:03:04"} {
		if !strings.Contains(want, tag) {
			t.Fatalf("no %s after the first cover:\n%s", tag, want)
		}
	}
	covers := func() [][]byte {
		t.Helper()
		c, err := mp4tags.Covers(src)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	first := covers()
	if _, err := Apply(context.Background(), src, Options{OffsetSeconds: 1.5}); err != nil {
		t.Fatal(err)
	}
	if got := covers(); len(got) != 1 || bytes.Equal(got[0], first[0]) {
		t.Errorf("%d covers after the second pick, or it is still the first", len(got))
	}
	if got := read(); got != want {
		t.Errorf("a pick changed\n%s\nto\n%s", want, got)
	}
	if err := TurnCovers(context.Background(), src, 90, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != want {
		t.Errorf("a turn changed\n%s\nto\n%s", want, got)
	}

	// With several covers the pick takes the first one's place, which is the
	// one shown, and a turn keeps their order.
	pair := [][]byte{first[0], covers()[0]}
	inputs := []string{"-v", "error", "-y", "-i", clip}
	for i, c := range pair {
		p := filepath.Join(dir, strconv.Itoa(i)+".jpg")
		if err := os.WriteFile(p, c, 0o644); err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, "-i", p)
	}
	run("ffmpeg", append(inputs, "-map", "0", "-map", "1", "-map", "2", "-c", "copy",
		"-disposition:v:1", "attached_pic", "-disposition:v:2", "attached_pic", src)...)
	pair = covers()
	if len(pair) != 2 {
		t.Fatalf("the test file has %d covers, want 2", len(pair))
	}
	if _, err := Apply(context.Background(), src, Options{OffsetSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	if got := covers(); len(got) != 2 || bytes.Equal(got[0], pair[0]) || !bytes.Equal(got[1], pair[1]) {
		t.Errorf("a pick did not replace the first of %d covers alone", len(got))
	}
	if err := TurnCovers(context.Background(), src, 180, nil); err != nil {
		t.Error(err)
	}
}

// TestPreviewMatchesWhatApplyEmbeds is Preview's whole reason to exist.
// Not byte-identical — the mux step re-encodes Preview's JPEG a second
// time into the container's mjpeg cover stream (`-c:v:N mjpeg`), so the
// exact bytes differ by nothing more than a second lossy JPEG pass — but
// the same frame, same crop, same scale, verified with SSIM against the
// actual embedded cover rather than trusted on the strength of "it calls
// the same code". A caller showing someone a Preview and taking a Save
// click needs this to be true.
func TestPreviewMatchesWhatApplyEmbeds(t *testing.T) {
	requireFFmpeg(t)
	src := filepath.Join(t.TempDir(), "clip.mp4")
	synthClip(t, src) // 640x480

	crop := &Rect{X: 0.1, Y: 0.1, W: 0.6, H: 0.6}
	previewed, err := Preview(context.Background(), src, 0.5, crop)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if len(previewed) == 0 {
		t.Fatal("Preview returned no bytes")
	}
	previewJPEG := filepath.Join(t.TempDir(), "preview.jpg")
	if err := os.WriteFile(previewJPEG, previewed, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Apply(context.Background(), src, Options{OffsetSeconds: 0.5, Crop: crop}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	embeddedJPEG := extractCover(t, src)

	if ssim := ssimBetween(t, previewJPEG, embeddedJPEG); ssim < 0.98 {
		t.Errorf("SSIM(preview, embedded) = %.4f, want >= 0.98 — Preview showed a materially different image than what got embedded", ssim)
	}
}

// extractCover pulls a file's attached_pic stream out to a JPEG file, for
// comparing against what Preview returned.
func extractCover(t *testing.T, path string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "cover.jpg")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-i", path, "-map", "0:v:1", "-c", "copy", dst).CombinedOutput(); err != nil {
		t.Fatalf("extracting cover: %v: %s", err, out)
	}
	return dst
}

// ssimBetween runs ffmpeg's ssim filter over two same-size images and
// returns the "All" score (0..1, 1 = identical) — the standard way to
// assert "the same picture" across a lossy re-encode, where a byte
// compare would legitimately fail.
func ssimBetween(t *testing.T, a, b string) float64 {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-i", a, "-i", b,
		"-lavfi", "ssim", "-f", "null", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("ssim: %v: %s", err, out)
	}
	m := regexp.MustCompile(`All:([0-9.]+)`).FindSubmatch(out)
	if m == nil {
		t.Fatalf("could not parse SSIM from ffmpeg output: %s", out)
	}
	v, err := strconv.ParseFloat(string(m[1]), 64)
	if err != nil {
		t.Fatalf("parsing SSIM %q: %v", m[1], err)
	}
	return v
}

// TestPreviewLeavesTheFileUntouched is the read-only half of Preview's
// contract: it must never write to abs, unlike Apply.
func TestPreviewLeavesTheFileUntouched(t *testing.T) {
	requireFFmpeg(t)
	src := filepath.Join(t.TempDir(), "clip.mp4")
	synthClip(t, src)
	before, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Preview(context.Background(), src, 0.5, &Rect{X: 0, Y: 0, W: 0.5, H: 1}); err != nil {
		t.Fatalf("Preview: %v", err)
	}

	after, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("Preview must never write to the source file")
	}
}

// TestPreviewOnRotatedClip is Preview's own copy of the rotation
// regression: cropDims must swap width/height for a rotated source here
// exactly as Apply's does, or a portrait crop request fails the same way
// finding 7 (2bc4767) already fixed for the write path.
func TestPreviewOnRotatedClip(t *testing.T) {
	requireFFmpeg(t)
	src := filepath.Join(t.TempDir(), "portrait.mp4")
	synthRotatedClip(t, src, 90)

	// The same portrait-shaped crop thumbnailpicker.tsx's centeredCrop
	// computes for a rotated (480x640 displayed) 640x480-coded source.
	data, err := Preview(context.Background(), src, 0.5, &Rect{X: 0, Y: 0.21875, W: 1, H: 0.5625})
	if err != nil {
		t.Fatalf("Preview on a rotated clip: %v (the crop must be measured against the rotated 480x640 display frame, not the coded 640x480)", err)
	}
	if len(data) == 0 {
		t.Fatal("Preview returned no bytes")
	}
}

// TestPreviewRefusesMovWithoutTouchingTheFile mirrors Apply's own .mov
// refusal test: Preview shares the same container guard.
func TestPreviewRefusesMovWithoutTouchingTheFile(t *testing.T) {
	requireFFmpeg(t)
	src := filepath.Join(t.TempDir(), "clip.mov")
	synthClip(t, src)
	before, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	_, err = Preview(context.Background(), src, 0.5, nil)
	if err == nil {
		t.Fatal("Preview on a .mov must be refused")
	}
	if !errors.Is(err, ErrUnsupportedContainer) {
		t.Errorf("want ErrUnsupportedContainer; got %v", err)
	}

	after, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("a refused preview must leave the file byte-identical")
	}
}
