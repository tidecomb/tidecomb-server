package hls

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/keyframes"
)

func requireFFmpeg(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
}

// synthVideo writes a synthetic video of the given length and codecs — the
// CLAUDE.md-documented way to get real, licensable test media without a
// fixture binary in the repo.
func synthVideo(t *testing.T, path, vcodec, acodec string, seconds int) {
	t.Helper()
	d := strconv.Itoa(seconds)
	out, err := exec.Command("ffmpeg", "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25:duration="+d,
		"-f", "lavfi", "-i", "sine=frequency=440:duration="+d,
		"-c:v", vcodec, "-preset", "ultrafast", "-g", "50",
		"-c:a", acodec, "-shortest", path).CombinedOutput()
	if err != nil {
		t.Skipf("cannot synthesize %s/%s with this ffmpeg: %v: %s", vcodec, acodec, err, out)
	}
}

// firstPTS reports the presentation timestamp of a segment's first packet,
// which is where the player will place it on the timeline.
func firstPTS(t *testing.T, path string) float64 {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-of", "csv=p=0",
		"-show_entries", "packet=pts_time", "-read_intervals", "%+#1", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	f, err := strconv.ParseFloat(strings.Trim(strings.TrimSpace(string(out)), ","), 64)
	if err != nil {
		t.Fatalf("parsing pts of %s from %q: %v", path, out, err)
	}
	return f
}

// segmentBytes totals what the session currently has on disk.
func segmentBytes(t *testing.T, dir string) int64 {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range ents {
		if _, ok := segmentIndex(e.Name()); !ok {
			continue
		}
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}

// TestReEncodeAcrossALongFile is the tracker item's stated verification:
// peak footprint stays bounded across a long file. It plays a two-minute
// HEVC/AC-3 source — the "video" failure class, where both streams are
// re-encoded — end to end and watches what is on disk at every step.
func TestReEncodeAcrossALongFile(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "film.mp4")
	synthVideo(t, src, "libx265", "ac3", 120)

	srcInfo, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	sess := filepath.Join(dir, "sess")
	plan := PlanFor("hevc", "ac3")
	if plan.Lossless() {
		t.Fatalf("precondition: %+v should re-encode both streams", plan)
	}
	s, err := New(context.Background(), Options{
		Src: src, Dir: sess, Duration: 120, Plan: plan,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if s.Segments() != 30 {
		t.Fatalf("Segments() = %d, want 30", s.Segments())
	}

	var peakFiles int
	var peakBytes int64
	for n := 0; n < s.Segments(); n++ {
		path, err := s.Segment(context.Background(), n)
		if err != nil {
			t.Fatalf("segment %d: %v", n, err)
		}
		if info, err := os.Stat(path); err != nil || info.Size() == 0 {
			t.Fatalf("segment %d is missing or empty: %v", n, err)
		}
		if c := segmentFiles(t, sess); c > peakFiles {
			peakFiles = c
		}
		if b := segmentBytes(t, sess); b > peakBytes {
			peakBytes = b
		}
	}

	if peakFiles > windowSize {
		t.Errorf("peak %d segments on disk across a 30-segment file, want at most %d", peakFiles, windowSize)
	}
	// The decisive comparison: a whole-file transcode — the approach this
	// design exists to avoid — would have put something the size of the
	// source on disk. The window never came close.
	if peakBytes >= srcInfo.Size() {
		t.Errorf("peak %d bytes on disk for a %d byte source; the footprint is not bounded by the window",
			peakBytes, srcInfo.Size())
	}
	t.Logf("120s source %d bytes; peak on disk %d bytes in %d segments", srcInfo.Size(), peakBytes, peakFiles)
}

// TestSeekedRunLandsOnTheTimeline is the end-to-end check on the argument
// recipe: a producer restarted mid-file must emit timestamps at the point
// it was seeked to, or every restart stacks on top of the file's opening.
func TestSeekedRunLandsOnTheTimeline(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "film.mp4")
	synthVideo(t, src, "libx265", "ac3", 60)

	s, err := New(context.Background(), Options{
		Src: src, Dir: filepath.Join(dir, "sess"), Duration: 60, Plan: PlanFor("hevc", "ac3"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Straight to segment 7 without playing anything before it.
	path, err := s.Segment(context.Background(), 7)
	if err != nil {
		t.Fatalf("seeking to segment 7: %v", err)
	}
	want := 7 * SegmentDuration
	if got := firstPTS(t, path); math.Abs(got-want) > 0.5 {
		t.Errorf("segment 7 starts at %.3fs, want %.3fs — a seeked run is off the timeline", got, want)
	}
}

// TestStreamCopyProducesPlayableSegments covers the container-only failure
// class for real: H.264/AAC out of a Matroska file, which Firefox cannot
// demux, remuxed into segments with no encoder involved.
func TestStreamCopyProducesPlayableSegments(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "film.mkv")
	synthVideo(t, src, "libx264", "aac", 40)

	plan := PlanFor("h264", "aac")
	if !plan.Lossless() {
		t.Fatalf("precondition: %+v should copy both streams", plan)
	}
	s, err := New(context.Background(), Options{
		Src: src, Dir: filepath.Join(dir, "sess"), Duration: 40, Plan: plan,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for _, n := range []int{0, 1, 2} {
		path, err := s.Segment(context.Background(), n)
		if err != nil {
			t.Fatalf("segment %d: %v", n, err)
		}
		// The picture survived the remux as H.264, and there is real
		// audio beside it — a segment that muxed but carries nothing
		// would pass a mere size check.
		for _, want := range []struct{ sel, codec string }{{"v:0", "h264"}, {"a:0", "aac"}} {
			out, err := exec.Command("ffprobe", "-v", "error", "-of", "csv=p=0",
				"-select_streams", want.sel, "-show_entries", "stream=codec_name", path).Output()
			if err != nil {
				t.Fatalf("ffprobe segment %d %s: %v", n, want.sel, err)
			}
			// First field only: an MPEG-TS segment carries a program,
			// so ffprobe reports the selected stream once under that and
			// once at the top level.
			got := strings.Fields(string(out))
			if len(got) == 0 || got[0] != want.codec {
				t.Errorf("segment %d stream %s = %v, want %q", n, want.sel, got, want.codec)
			}
		}
		// ⚠️ Not redundant with the codec check above. A video track that
		// muxed with no timestamps still reports "h264" here while
		// carrying no picture at all, which is exactly how the AVI copy
		// bug survived this test — see TestStreamCopyOutOfAVIKeepsThePicture.
		if got := videoSize(t, path); got != "320,240" {
			t.Errorf("segment %d is %s, want 320,240", n, got)
		}
	}
}

// videoSize reports a segment's coded picture size.
//
// This exists because codec_name alone is not evidence the picture
// survived: a segment whose video track muxed with no timestamps still
// reports "h264", and still plays as audio over a black rectangle. The
// dimensions are what distinguish the two.
func videoSize(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-of", "csv=p=0",
		"-select_streams", "v:0", "-show_entries", "stream=width,height", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return "no video stream"
	}
	return f[0]
}

// TestStreamCopyOutOfAVIKeepsThePicture is the regression test for the one
// case where the free path silently produced nothing to look at.
//
// AVI has no PTS/DTS distinction, so H.264 **with B-frames** leaves it
// carrying no usable timestamps; the MPEG-TS muxer then refuses the video
// stream ("first pts and dts value must be set") and the segment mixes real
// audio with a 0x0 video track. No error reaches the player, which just
// shows a black rectangle with sound.
//
// ⚠️ The B-frames are the whole reproduction, and the reason this went
// unnoticed: an AVI synthesized with `-preset ultrafast` (as the other
// tests here do) emits none and copies perfectly, and so does every mkv.
// It was found by feeding the engine a real avi/h264 file from the library
// — 10 of the 14 there were affected — and it reaches the browser and the
// Apple clients alike.
//
// Asserting on dimensions rather than codec_name is deliberate: see
// videoSize. Reverting the -fflags +genpts in args() fails this test.
func TestStreamCopyOutOfAVIKeepsThePicture(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "legacy.avi")
	d := "8"
	out, err := exec.Command("ffmpeg", "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25:duration="+d,
		"-f", "lavfi", "-i", "sine=frequency=440:duration="+d,
		// -bf 3 is the point of the fixture, not incidental.
		"-c:v", "libx264", "-preset", "medium", "-bf", "3", "-g", "25",
		"-c:a", "mp3", "-shortest", src).CombinedOutput()
	if err != nil {
		t.Skipf("cannot synthesize an AVI with this ffmpeg: %v: %s", err, out)
	}
	if got := videoSize(t, src); got != "320,240" {
		t.Fatalf("precondition: source is %s, want 320,240", got)
	}

	plan := PlanFor("h264", "mp3")
	if !plan.Lossless() {
		t.Fatalf("precondition: %+v should copy both streams", plan)
	}
	s, err := New(context.Background(), Options{
		Src: src, Dir: filepath.Join(dir, "sess"), Duration: 8, Plan: plan,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	path, err := s.Segment(context.Background(), 0)
	if err != nil {
		t.Fatalf("segment 0: %v", err)
	}
	if got := videoSize(t, path); got != "320,240" {
		t.Errorf("copied segment is %s, want 320,240 — the picture did not survive the remux", got)
	}
}

// TestLongGOPCopyDriftsAndReEncodeDoesNot reproduces the 2026-10-11 finding
// (drift.go) with x264's default keyint=250 at 30 fps, an 8.33 s GOP: the
// bounded probe flags it, a stream copy's segment 10 starts far from the
// 40 s the playlist promises, and the re-encode the server switches to
// starts exactly there.
func TestLongGOPCopyDriftsAndReEncodeDoesNot(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "film.mkv")
	out, err := exec.Command("ffmpeg", "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=30:duration=120",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=120",
		"-c:v", "libx264", "-preset", "ultrafast", "-x264-params", "keyint=250:min-keyint=250:scenecut=0",
		"-c:a", "aac", "-shortest", src).CombinedOutput()
	if err != nil {
		t.Skipf("cannot synthesize long-GOP H.264 with this ffmpeg: %v: %s", err, out)
	}

	ks, err := keyframes.Index(context.Background(), src, keyframes.NewWindow(20, ProbeWindow))
	if err != nil {
		t.Fatal(err)
	}
	if !CopyDrifts(ks) {
		t.Fatalf("keyframes %v: CopyDrifts = false for an 8.33 s GOP", ks)
	}

	tenth := func(plan Plan) float64 {
		s, err := New(context.Background(), Options{Src: src, Dir: filepath.Join(dir, string(plan.Video)), Duration: 120, Plan: plan})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		// Played on from a seek, the way the Fire did.
		var path string
		for n := 5; n <= 10; n++ {
			if path, err = s.Segment(context.Background(), n); err != nil {
				t.Fatalf("%s segment %d: %v", plan.Video, n, err)
			}
		}
		return firstPTS(t, path)
	}
	want := 10 * SegmentDuration
	copied, encoded := tenth(PlanFor("h264", "aac")), tenth(Plan{Video: Encode, Audio: Copy})
	t.Logf("segment 10 (nominal %.0fs): copy starts at %.3fs, re-encode at %.3fs", want, copied, encoded)
	if got := copied; math.Abs(got-want) < SegmentDuration {
		t.Errorf("copy: segment 10 starts at %.3fs, near %.0fs; the drift this test pins has gone, so revisit CopyDrifts", got, want)
	}
	if got := encoded; math.Abs(got-want) > 0.1 {
		t.Errorf("re-encode: segment 10 starts at %.3fs, want %.3fs", got, want)
	}
}

// A High 10 H.264 file stream-copies to a segment that is still High 10, which
// most devices show black. WithPixFmt turns the copy into an encode, and the
// first segment comes out High / yuv420p.
func TestHigh10SourceIsReEncodedToYUV420P(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "ten.mp4")
	out, err := exec.Command("ffmpeg", "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=12",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "50",
		"-pix_fmt", "yuv420p10le", "-profile:v", "high10",
		"-c:a", "aac", "-shortest", src).CombinedOutput()
	if err != nil {
		t.Skipf("cannot synthesize High 10 H.264 with this ffmpeg: %v: %s", err, out)
	}
	probe := func(path string) string {
		o, err := exec.Command("ffprobe", "-v", "error", "-of", "csv=p=0",
			"-select_streams", "v:0", "-show_entries", "stream=profile,pix_fmt", path).Output()
		if err != nil {
			t.Fatalf("ffprobe %s: %v", path, err)
		}
		// One line per stream; a TS segment repeats it under its program.
		return strings.Split(strings.TrimSpace(string(o)), "\n")[0]
	}
	if got := probe(src); got != "High 10,yuv420p10le" {
		t.Fatalf("precondition: source is %q", got)
	}
	plan := PlanFor("h264", "aac").WithPixFmt("yuv420p10le")
	if plan.Video != Encode {
		t.Fatalf("plan = %+v, want the video encoded", plan)
	}
	s, err := New(context.Background(), Options{
		Src: src, Dir: filepath.Join(dir, "sess"), Duration: 12, Plan: plan,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	path, err := s.Segment(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := probe(path); got != "High,yuv420p" {
		t.Errorf("first segment is %q, want High,yuv420p", got)
	}
}
