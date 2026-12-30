package videocut

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/keyframes"
)

func TestValidateRange(t *testing.T) {
	cases := []struct {
		name     string
		r        Range
		duration float64
		wantErr  bool
	}{
		{"ok", Range{Start: 1, End: 5}, 10, false},
		{"ok unknown duration", Range{Start: 1, End: 5}, 0, false},
		{"nan start", Range{Start: math.NaN(), End: 5}, 10, true},
		{"inf end", Range{Start: 1, End: math.Inf(1)}, 10, true},
		{"negative start", Range{Start: -1, End: 5}, 10, true},
		{"inverted", Range{Start: 5, End: 1}, 10, true},
		{"zero length", Range{Start: 5, End: 5}, 10, true},
		{"past duration", Range{Start: 1, End: 11}, 10, true},
		{"exactly at duration", Range{Start: 1, End: 10}, 10, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateRange(c.r, c.duration)
			if (err != nil) != c.wantErr {
				t.Errorf("ValidateRange(%+v, %v) err = %v, wantErr %v", c.r, c.duration, err, c.wantErr)
			}
			if err != nil && !errors.Is(err, ErrInvalidRange) {
				t.Errorf("error should wrap ErrInvalidRange so callers can tell it apart from other failures: %v", err)
			}
		})
	}
}

func TestOnKeyframe(t *testing.T) {
	times := []float64{0, 1.48, 4.92, 6.44}
	if !OnKeyframe(4.92, times) {
		t.Error("an exact match must count as on a keyframe")
	}
	if !OnKeyframe(4.9205, times) {
		t.Error("a sub-millisecond difference must still count as on a keyframe")
	}
	if OnKeyframe(4.95, times) {
		t.Error("30ms off must not count as on a keyframe")
	}
	if OnKeyframe(2.0, nil) {
		t.Error("an empty keyframe list must never match")
	}
}

func TestFormatSecondsMicroseconds(t *testing.T) {
	cases := map[float64]string{
		0:            "0.000000",
		1.2345:       "1.234500",
		49.066666667: "49.066667", // was "49.066": before the keyframe
		10.9999999:   "11.000000",
	}
	for in, want := range cases {
		if got := formatSeconds(in); got != want {
			t.Errorf("formatSeconds(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestSnapToKeyframe(t *testing.T) {
	times := []float64{0, 8.333333, 49.066667}
	if kf, ok := SnapToKeyframe(49.067, times); !ok || kf != 49.066667 {
		t.Errorf("SnapToKeyframe(49.067) = %v, %v; want the keyframe's own 49.066667", kf, ok)
	}
	if _, ok := SnapToKeyframe(49.07, times); ok {
		t.Error("3ms off a keyframe is not on it")
	}
	if got := (Range{Start: 49.066667, End: 60}).SrcArgs(); got[1] != "49.066669" {
		t.Errorf("SrcArgs = %v, want the keyframe plus copyStartBias", got)
	}
}

// TestArgsEmitNoEncoderArgs is the item's own required assertion (stage 2
// verification): a banned-args check catches a silent re-encode an
// output-file check would not. Same technique as
// internal/hls/hls_test.go:61's TestCopyPathEmitsNoEncoderArgs.
func TestArgsEmitNoEncoderArgs(t *testing.T) {
	r := Range{Start: 1.5, End: 8.25}
	args := r.Args()
	srcArgs := r.SrcArgs()
	joined := strings.Join(append(append([]string{}, srcArgs...), args...), " ")

	for _, banned := range []string{
		"libx264", "libx265", "aac", "-crf", "-preset",
		"-b:a", "-force_key_frames", "-pix_fmt",
	} {
		for _, a := range append(append([]string{}, srcArgs...), args...) {
			if a == banned {
				t.Errorf("lossless cut passed encoder argument %q: %s", banned, joined)
			}
		}
	}
	if !slicesContain(args, "copy") {
		t.Errorf("lossless cut did not stream-copy anything: %s", joined)
	}
	// -ss belongs in SrcArgs (an input-side seek), not Args — see Args'
	// own doc comment for why an output-side -ss/-to mis-trims a B-frame
	// source.
	if !slicesContain(srcArgs, "-ss") {
		t.Errorf("cut SrcArgs missing the -ss seek: %v", srcArgs)
	}
	if slicesContain(args, "-ss") || slicesContain(args, "-to") {
		t.Errorf("cut Args must not carry -ss/-to (output-side trimming mis-cuts B-frame sources): %s", joined)
	}
	if !slicesContain(args, "-t") {
		t.Errorf("cut args missing the -t duration bound: %s", joined)
	}
}

func slicesContain(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

func TestSupported(t *testing.T) {
	for _, ext := range []string{".mp4", ".mov", ".m4v", ".m4a", ".m4b"} {
		if !Supported("x" + ext) {
			t.Errorf("Supported(%q) = false, want true", ext)
		}
	}
	for _, ext := range []string{".mkv", ".avi", ".webm"} {
		if Supported("x" + ext) {
			t.Errorf("Supported(%q) = true, want false", ext)
		}
	}
}

// TestWriteCutsExactlyOnKeyframe is the item's own most important
// correctness bar (finding 1): a lossless cut must begin on the real
// keyframe the source has, not an assumed or averaged one. A synthesized
// file with deliberately irregular forced keyframes is what makes this
// provable — an evenly-spaced fixture could pass by accident.
func TestWriteCutsExactlyOnKeyframe(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=10:duration=10",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=10",
		"-force_key_frames", "0,1.5,3.0,7.0,7.5",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", src).CombinedOutput()
	if err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}

	kf, err := keyframes.Index(context.Background(), src, keyframes.Window{})
	if err != nil {
		t.Fatalf("keyframes.Index: %v", err)
	}
	if len(kf) < 3 {
		t.Fatalf("fixture did not produce enough keyframes: %v", kf)
	}
	start := kf[1] // the ~1.5s one, deliberately not 0
	end := kf[3]   // the ~7.0s one

	dst := filepath.Join(dir, "cut.mp4")
	if err := Write(context.Background(), src, dst, Range{Start: start, End: end}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// The real correctness bar is not that the output's own pts labels
	// equal the request — ffmpeg is free to rebase a -c copy trim's
	// timestamps near zero, and empirically does so for some real-world
	// files while leaving this exact synthetic fixture's absolute values
	// alone (found while doing the item's required real-library
	// verification pass against a real iPhone .mov, where the rebase
	// happened and an assertion pinned to absolute pts would have failed
	// a perfectly correct cut). What must hold, and what -c copy cannot
	// get wrong without ffmpeg itself erroring, is that the cut's decoded
	// frames are exactly the source's own frames starting at the right
	// keyframe — proof it began in the right place and lost nothing in
	// between.
	//
	// Compared per frame, as a prefix, rather than one aggregate checksum
	// over the whole clip: Args' own doc comment accepts up to ~1 extra
	// frame at the end ("-t" truncates to the next frame boundary at or
	// after the requested duration, not exactly on it), which would make
	// two otherwise-identical clips of slightly different length hash
	// differently in aggregate despite every shared frame matching.
	gotFrames := decodedFrameHashes(t, dst, 0, 0)
	wantFrames := decodedFrameHashes(t, src, start, end)
	if len(gotFrames) < len(wantFrames) {
		t.Fatalf("cut produced %d frames, want at least the source window's %d", len(gotFrames), len(wantFrames))
	}
	for i, want := range wantFrames {
		if gotFrames[i] != want {
			t.Errorf("frame %d differs: got %s, want %s", i, gotFrames[i], want)
		}
	}

	// faststart layout, same requirement as chapterwrite's remux.
	if moov, mdat := atomOffset(t, dst), atomOffset2(t, dst); moov > mdat {
		t.Errorf("moov (@%d) is after mdat (@%d); output is not faststart", moov, mdat)
	}

	// Audio and video survived, same codecs (stream-copied, unchanged).
	// ffprobe's csv writer ignores the field order given to -show_entries
	// and emits its own fixed internal schema order (codec_name before
	// codec_type) regardless — see internal/scan/movconvert_test.go's
	// identical note — so this checks substrings rather than a
	// position-dependent split.
	streams := strings.Join(probeStreamLines(t, dst), " ")
	if !strings.Contains(streams, "aac") || !strings.Contains(streams, "audio") {
		t.Errorf("audio stream missing or re-encoded after cut: %q", streams)
	}
	if !strings.Contains(streams, "h264") || !strings.Contains(streams, "video") {
		t.Errorf("video stream missing or re-encoded after cut: %q", streams)
	}
}

// TestWriteKeepsRating: a cut keeps the rating, which ffmpeg's mov/mp4 muxer drops.
func TestWriteKeepsRating(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	if _, err := exec.LookPath("kid3-cli"); err != nil {
		t.Skip("kid3-cli not installed")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	run(t, "ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=128x72:rate=10:duration=6",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", src)
	run(t, "kid3-cli", "-c", "set rating 80", src)

	dst := filepath.Join(dir, "cut.mp4")
	if err := Write(context.Background(), src, dst, Range{Start: 0, End: 3}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := strings.TrimSpace(runOut(t, "kid3-cli", "-c", "get rating", dst))
	if got != "80" {
		t.Errorf("rating after cut = %q, want 80", got)
	}
}

// TestWriteRefusesUnsupportedContainerWithoutTouchingTheFile mirrors
// chapterwrite's identical regression test: remux.MuxFormat only knows
// "mov" and "mp4", so a container outside that family must be refused
// before ffmpeg ever runs.
func TestWriteRefusesUnsupportedContainerWithoutTouchingTheFile(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mkv")
	run(t, "ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=128x72:rate=10:duration=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", src)

	before, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(dir, "cut.mkv")
	err = Write(context.Background(), src, dst, Range{Start: 0, End: 1})
	if err == nil {
		t.Fatal("Write on a .mkv must be refused")
	}
	if !errors.Is(err, ErrUnsupportedContainer) {
		t.Errorf("want ErrUnsupportedContainer; got %v", err)
	}
	after, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("a refused write must leave the source byte-identical")
	}
	if _, err := os.Stat(dst); err == nil {
		t.Error("a refused write must not produce a destination file")
	}
}

// A cut keeps every cover, in a .mov too, where ffmpeg alone would drop it.
func TestWriteKeepsCovers(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	dir := t.TempDir()
	png, jpg, made := filepath.Join(dir, "a.png"), filepath.Join(dir, "b.jpg"), filepath.Join(dir, "made.mp4")
	run(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=c=red:s=64x64:d=1", "-frames:v", "1", png)
	run(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=s=48x48:d=1", "-frames:v", "1", jpg)
	run(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=128x72:rate=10:duration=4", "-i", png, "-i", jpg,
		"-map", "0", "-map", "1", "-map", "2", "-c", "copy", "-c:v:0", "libx264", "-g", "10", "-pix_fmt:v:0", "yuv420p",
		"-disposition:v:1", "attached_pic", "-disposition:v:2", "attached_pic", made)
	covers := func(path string) (out string) {
		for _, n := range []string{"0:v:1", "0:v:2"} {
			b, err := exec.Command("ffmpeg", "-v", "error", "-i", path, "-map", n, "-c", "copy", "-f", "md5", "-").CombinedOutput()
			if err != nil {
				t.Errorf("%s: cover %s: %v: %s", filepath.Base(path), n, err, b)
			}
			out += string(b)
		}
		return out
	}
	want := covers(made)
	for _, name := range []string{"a.mov", "a.mp4"} {
		src, dst := filepath.Join(dir, name), filepath.Join(dir, "cut-"+name)
		b, err := os.ReadFile(made)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(src, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Write(context.Background(), src, dst, Range{Start: 1, End: 3}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := covers(dst); got != want {
			t.Errorf("%s: covers %s, want %s", name, got, want)
		}
	}
}

// TestWriteDropsChapters confirms the deliberate -map_chapters -1 choice
// documented on Args: a trim shifts the timeline underneath a chapter's
// stored offset, so copying chapters verbatim across a cut would be worse
// than dropping them.
func TestWriteDropsChapters(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	run(t, "ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=128x72:rate=10:duration=8",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", src)

	meta := filepath.Join(dir, "chap.txt")
	if err := os.WriteFile(meta, []byte(";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=4000\ntitle=First\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	withChapters := filepath.Join(dir, "withchap.mp4")
	run(t, "ffmpeg", "-v", "error", "-y", "-i", src, "-i", meta,
		"-map", "0", "-map_metadata", "0", "-map_chapters", "1", "-c", "copy", withChapters)

	dst := filepath.Join(dir, "cut.mp4")
	if err := Write(context.Background(), withChapters, dst, Range{Start: 0, End: 4}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_chapters",
		"-of", "csv=p=0", dst).Output()
	if err != nil {
		t.Fatalf("ffprobe show_chapters: %v", err)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Errorf("cut output still has chapters: %q; -map_chapters -1 should have dropped them", out)
	}
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", name, err, out)
	}
}

func runOut(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return string(out)
}

// decodedFrameHashes decodes path's video (no audio) and returns ffmpeg's
// own per-frame checksums in order, optionally windowed to [start, end)
// (both zero means the whole file). One checksum per frame, rather than
// one aggregate over the whole clip, is what makes a prefix comparison
// possible — see TestWriteCutsExactlyOnKeyframe's comment on why that
// matters. This is a content proof rather than a container one: it is
// unaffected by whatever pts labels a -c copy trim's muxer chooses to
// write, so it is what actually proves a cut began at the right frame and
// dropped nothing in between.
func decodedFrameHashes(t *testing.T, path string, start, end float64) []string {
	t.Helper()
	args := []string{"-v", "error", "-i", path}
	if end > start {
		args = append(args, "-ss", strconv.FormatFloat(start, 'f', -1, 64),
			"-to", strconv.FormatFloat(end, 'f', -1, 64))
	}
	args = append(args, "-an", "-c:v", "rawvideo", "-f", "framemd5", "-")
	out, err := exec.Command("ffmpeg", args...).Output()
	if err != nil {
		t.Fatalf("ffmpeg framemd5 of %s: %v", path, err)
	}
	var hashes []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		hashes = append(hashes, fields[len(fields)-1])
	}
	return hashes
}

func probeStreamLines(t *testing.T, path string) []string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "stream=codec_type,codec_name", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe codecs: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

// atomOffset/atomOffset2 return the byte offsets of the "moov" and "mdat"
// top-level MP4 boxes; split into two names only because this file already
// has a generically-named helper convention (chapterwrite's atomOffset
// takes a `want` parameter, but two calls with two names read clearer
// inline above).
func atomOffset(t *testing.T, path string) int64  { return boxOffset(t, path, "moov") }
func atomOffset2(t *testing.T, path string) int64 { return boxOffset(t, path, "mdat") }

func boxOffset(t *testing.T, path, want string) int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var off int64
	for off+8 <= int64(len(data)) {
		size := int64(binary.BigEndian.Uint32(data[off : off+4]))
		typ := string(data[off+4 : off+8])
		if typ == want {
			return off
		}
		if size < 8 {
			break
		}
		off += size
	}
	return -1
}
