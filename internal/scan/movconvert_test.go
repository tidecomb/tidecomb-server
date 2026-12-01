package scan

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/subwrite"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// synthMOVTwoAudio builds a real .mov carrying a video stream, an AAC audio
// stream (index 0, MP4-legal), and a second, unrelated audio stream (index
// 1, pcm_u8, which convert's own mp4Audio table does not accept) — the
// smallest fully-synthesizable stand-in for a real iPhone .mov's Apple-only
// companion tracks (spatial audio, opaque per-frame metadata, all reported
// by ffprobe as codec "none"). ffmpeg's "mov" flavor happily authors and
// copies both; verified by hand that a blanket "-map 0" into MP4 then fails
// with exactly the field report's error class: "Could not find tag for
// codec pcm_u8 in stream #2, codec not currently supported in container".
func synthMOVTwoAudio(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=15:duration=0.5",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.5",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=0.5",
		"-map", "0:v", "-map", "1:a", "-map", "2:a",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a:0", "aac", "-c:a:1", "pcm_u8",
		"-f", "mov", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing a two-audio-stream .mov: %v: %s", err, out)
	}
}

// synthMOVBadAudio builds a real, valid .mov whose *primary* (first) audio
// stream is not MP4-legal — adpcm, the same real-camera pairing
// convert.PlanFor would re-encode. convert.PlanLossless must refuse this
// instead: re-encoding audio is exactly what this action promises never to
// do.
func synthMOVBadAudio(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=15:duration=0.5",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.5",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "adpcm_ima_wav",
		"-f", "mov", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing an adpcm .mov: %v: %s", err, out)
	}
}

// synthClipForScan writes a tiny real MP4, for the "already .mp4, not a
// .mov" skip case.
func synthClipForScan(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=15:duration=0.5",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
}

// TestConvertMovFileDropsUnmappableExtraStream is the regression test for
// the bug a real iPhone 17 Pro .mov hit: a blanket "-map 0" (convert.Plan's
// old behaviour) fails outright the moment a source carries any stream the
// MP4 muxer cannot represent — verified with a real device file whose
// spatial-audio companion track ffprobe reports as codec "none". The fix
// (convert.Plan.Args mapping only the first video and first audio stream)
// is proven here end to end through ConvertMovFile itself, not just as a
// unit test of Args' string output.
func TestConvertMovFileDropsUnmappableExtraStream(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mov")
	synthMOVTwoAudio(t, src)

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	out, err := ConvertMovFile(ctx, s, lib, before.ID)
	if err != nil {
		t.Fatalf("ConvertMovFile: %v", err)
	}
	if out.Status != "converted" {
		t.Fatalf("status = %q, reason = %q — want converted", out.Status, out.Reason)
	}

	dst := filepath.Join(lib.Path, "clip.mp4")
	streams, err := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "stream=codec_type,codec_name", "-of", "csv=p=0", dst).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", dst, err)
	}
	// ffprobe's csv writer ignores the field order given to -show_entries
	// and emits its own fixed internal schema order (codec_name before
	// codec_type) regardless — see internal/thumbembed's own note on the
	// same surprise.
	got := string(streams)
	if !strings.Contains(got, "h264,video") {
		t.Errorf("video stream missing or changed: %q", got)
	}
	if !strings.Contains(got, "aac,audio") {
		t.Errorf("primary aac audio stream missing: %q", got)
	}
	if strings.Contains(got, "pcm_u8") {
		t.Errorf("the unmappable second audio stream should have been dropped, not carried across: %q", got)
	}
	// Dropped, but never silently: the user is told what an MP4 could not hold.
	// Named by stream, with the audio that was kept — never just a count.
	if !strings.Contains(out.Reason, "Audio 2: PCM (8-bit), mono (dropped)") ||
		!strings.Contains(out.Reason, "Kept Audio 1: AAC, mono (copy)") {
		t.Errorf("reason = %q, want the dropped pcm_u8 track and the kept AAC track named", out.Reason)
	}

	after := oneFile(t, s)
	if after.ID != before.ID {
		t.Errorf("record id changed: %s -> %s", before.ID, after.ID)
	}
	if after.Path != "clip.mp4" {
		t.Errorf("path = %q, want clip.mp4", after.Path)
	}
}

// TestConvertMovFileRefusesIncompatibleAudioWithoutTouchingTheFile is
// PlanLossless's whole reason to exist: PlanFor would re-encode adpcm audio,
// which is exactly the generation-loss risk this action promises never to
// take. It must refuse instead, leaving the original byte-identical.
func TestConvertMovFileRefusesIncompatibleAudioWithoutTouchingTheFile(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mov")
	synthMOVBadAudio(t, src)

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)
	beforeBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	out, err := ConvertMovFile(ctx, s, lib, before.ID)
	if err != nil {
		t.Fatalf("ConvertMovFile: %v", err)
	}
	if out.Status != "refused" {
		t.Fatalf("status = %q, want refused (adpcm audio cannot be copied)", out.Status)
	}
	if out.Reason == "" {
		t.Error("a refusal must explain itself")
	}

	afterBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Error("a refused conversion must leave the original byte-identical")
	}
	if _, err := os.Stat(filepath.Join(lib.Path, "clip.mp4")); !os.IsNotExist(err) {
		t.Error("a refused conversion must not leave a partial .mp4 behind")
	}
}

// TestConvertMovFileSkipsNonMov and TestConvertMovFileSkipsExistingMp4Sibling
// cover the two ordinary, non-error "nothing to do here" outcomes.
func TestConvertMovFileSkipsNonMov(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	synthClipForScan(t, filepath.Join(lib.Path, "already.mp4"))

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)
	out, err := ConvertMovFile(ctx, s, lib, f.ID)
	if err != nil {
		t.Fatalf("ConvertMovFile: %v", err)
	}
	if out.Status != "skipped" {
		t.Errorf("status = %q, want skipped for a non-.mov file", out.Status)
	}
}

func TestConvertMovFileSkipsExistingMp4Sibling(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mov")
	synthMOV(t, src, "")
	if err := os.WriteFile(filepath.Join(lib.Path, "clip.mp4"), []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	id, ok, err := s.FileIDByPath(ctx, lib.ID, "clip.mov")
	if err != nil || !ok {
		t.Fatalf("looking up clip.mov: ok=%v err=%v", ok, err)
	}
	out, err := ConvertMovFile(ctx, s, lib, id)
	if err != nil {
		t.Fatalf("ConvertMovFile: %v", err)
	}
	if out.Status != "skipped" {
		t.Errorf("status = %q, want skipped when a .mp4 sibling already exists", out.Status)
	}
}

// TestConvertMovFilePreservesTranscript is finding 6b's case, constructed
// deliberately rather than found by accident: transcribe a file, convert
// it, re-probe. Before this stage's fix to convert.Plan.Args, PlanLossless's
// output never mapped subtitle streams at all ("-map 0:v:0? -map 0:a:0?
// -map_metadata 0", no "-map 0:s?"), so converting a .mov a user had just
// had transcribed — the exact "convert it to .mp4 first" escape hatch
// subwrite.ErrUnsupportedContainer itself recommends for a container it
// won't write to — silently dropped the transcript it had just written.
// This is the real, reachable version of finding 6b: .mov is already
// MP4-family and already writable by subwrite, so nothing exotic (no MKV,
// no synthesized bitmap codec) is needed to hit it — the ordinary
// dashboard "Convert to MP4" action on any transcribed .mov did.
func TestConvertMovFilePreservesTranscript(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mov")
	synthMOV(t, src, "")

	if err := subwrite.Write(ctx, src, []subwrite.Cue{
		{Start: 0, End: 500 * time.Millisecond, Text: "hello"},
		{Start: 500 * time.Millisecond, End: time.Second, Text: "world"},
	}, subwrite.Options{Language: "en"}); err != nil {
		t.Fatalf("subwrite.Write: %v", err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	out, err := ConvertMovFile(ctx, s, lib, before.ID)
	if err != nil {
		t.Fatalf("ConvertMovFile: %v", err)
	}
	if out.Status != "converted" {
		t.Fatalf("status = %q, reason = %q — want converted", out.Status, out.Reason)
	}
	if out.Reason != "" {
		t.Errorf("a converted, all-text plan should have nothing to report, got %q", out.Reason)
	}

	dst := filepath.Join(lib.Path, "clip.mp4")
	srt, err := exec.Command("ffmpeg", "-v", "error", "-i", dst,
		"-map", "0:s:0", "-f", "srt", "-").Output()
	if err != nil {
		t.Fatalf("extracting subtitle track from %s: %v", dst, err)
	}
	got := string(srt)
	if !strings.Contains(got, "hello") || !strings.Contains(got, "world") {
		t.Errorf("converted file lost its transcript: %q", got)
	}
}

// TestConvertMovFileRetiresToTrash mirrors TestConvertRetiresToTrash for
// the id-driven path: the original lands in the library's default trash
// dir, not deleted outright — this action has no --trash-dir flag to opt
// out with, and trash.Dir is the same default the dashboard's own delete
// action retires into.
func TestConvertMovFileRetiresToTrash(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mov")
	synthMOV(t, src, "")

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)

	if out, err := ConvertMovFile(ctx, s, lib, f.ID); err != nil || out.Status != "converted" {
		t.Fatalf("ConvertMovFile: out=%+v err=%v", out, err)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, trash.Dir, "clip.mov")); err != nil {
		t.Errorf("original should be retired into %s: %v", trash.Dir, err)
	}
}

// TestConvertMovFileRemuxesMKV is the .mkv half of "Convert to MP4…"
// (encode-support-for-other-types tracker item): an .mkv holding
// MP4-native streams remuxes losslessly, keeping its record id. It also
// pins the three things an .mkv brings that a device .mov rarely does —
// HEVC with no fourcc (must come out hvc1, or AVFoundation will not play
// it), further audio tracks (every one MP4 can hold is carried; one it
// cannot is dropped and named), AC-3 audio (copied, with its decode caveat
// named) — and a text subtitle track (kept as mov_text).
func TestConvertMovFileRemuxesMKV(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	dir := t.TempDir()
	srt := filepath.Join(dir, "subs.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:00,900\nhello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(lib.Path, "clip.mkv")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=1",
		"-i", srt,
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:a", "-map", "4:s",
		"-metadata:s:a:1", "language=fra",
		"-c:v", "libx265", "-x265-params", "log-level=error", "-pix_fmt", "yuv420p",
		"-c:a:0", "ac3", "-c:a:1", "aac", "-c:a:2", "pcm_u8", "-c:s", "srt",
		// ⚠️ No "-shortest": with video and a subtitle input it can leave
		// ffmpeg deadlocked, about 1 run in 100 on a slow or busy machine
		// (FFmpeg 8.1.2 and 8.1.3). The inputs all end on their own.
		src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing mkv: %v: %s", err, out)
	}
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	out, err := ConvertMovFile(ctx, s, lib, before.ID)
	if err != nil {
		t.Fatalf("ConvertMovFile: %v", err)
	}
	if out.Status != "converted" {
		t.Fatalf("status = %q, reason = %q — want converted", out.Status, out.Reason)
	}
	for _, want := range []string{"Audio 3: PCM (8-bit), mono (dropped)",
		"Kept Audio 1: AC-3, mono (copy); Audio 2: AAC, mono, fra (copy)", "AC-3 audio is copied as-is"} {
		if !strings.Contains(out.Reason, want) {
			t.Errorf("reason = %q, want it to mention %q", out.Reason, want)
		}
	}
	dst := filepath.Join(lib.Path, "clip.mp4")
	got := probeStreams(t, dst)
	for _, want := range []string{"hevc,video,hvc1", "ac3,audio", "mov_text,subtitle"} {
		if !strings.Contains(got, want) {
			t.Errorf("streams = %q, want %q", got, want)
		}
	}
	if !strings.Contains(got, "aac,audio") || strings.Contains(got, "pcm_u8") {
		t.Errorf("streams = %q, want the second (aac) track carried and pcm_u8 dropped", got)
	}
	if n := strings.Count(got, ",audio,"); n != 2 {
		t.Errorf("audio streams = %d, want the two MP4 can hold", n)
	}
	// Per-stream metadata rides along: the second track is still French.
	lang, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:1",
		"-show_entries", "stream_tags=language", "-of", "csv=p=0", dst).Output()
	if err != nil || strings.TrimSpace(string(lang)) != "fra" {
		t.Errorf("second audio track language = %q (%v), want fra", lang, err)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, trash.Dir, "clip.mkv")); err != nil {
		t.Errorf("original .mkv should be retired into %s: %v", trash.Dir, err)
	}
	after := oneFile(t, s)
	if after.ID != before.ID || after.Path != "clip.mp4" {
		t.Errorf("record = %s %q, want id %s at clip.mp4", after.ID, after.Path, before.ID)
	}
}

// TestConvertMovFileRefusesVorbisMKV: the usual WebM-style .mkv carries
// Vorbis, which MP4 cannot hold — a lossless remux refuses and points at
// the re-encode, leaving the file untouched.
func TestConvertMovFileRefusesVorbisMKV(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mkv")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "vorbis", "-strict", "-2", "-ac", "2",
		"-shortest", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing vorbis mkv: %v: %s", err, out)
	}
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)
	out, err := ConvertMovFile(ctx, s, lib, f.ID)
	if err != nil {
		t.Fatalf("ConvertMovFile: %v", err)
	}
	if out.Status != "refused" || !strings.Contains(out.Reason, "use Encode…") {
		t.Fatalf("outcome = %q %q, want refused pointing at Encode…", out.Status, out.Reason)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("a refused convert must leave the .mkv in place: %v", err)
	}
}
