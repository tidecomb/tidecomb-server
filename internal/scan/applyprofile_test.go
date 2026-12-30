package scan

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/convert"
	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// testProfile is a small, fast profile for the test suite — the CRF value
// itself is inert for correctness here (internal/encodeprofile's own tests
// pin what Args() does with a given CRF).
func testProfile() encodeprofile.Profile {
	return encodeprofile.Profile{Name: "test", CRF: 32, AudioBitrate: encodeprofile.AudioBitrate128}
}

// synthMP4WithAudio builds a real, small h264/AAC MP4 — the ordinary case
// ApplyProfileFile exists for.
func synthMP4WithAudio(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac",
		"-shortest", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
}

// synthMOVWithAudio is synthMP4WithAudio's own fixture, muxed as .mov
// instead — the case ApplyProfileFile converts to .mp4 automatically.
func synthMOVWithAudio(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac",
		"-shortest", "-f", "mov", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing mov clip: %v: %s", err, out)
	}
}

// synthMP4VideoOnly is the same, with no audio stream at all — the profile
// must still apply cleanly (Args' "-c:a aac" is simply inert with nothing
// mapped for it).
func synthMP4VideoOnly(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing video-only clip: %v: %s", err, out)
	}
}

// synthMP4AudioOnly builds a real MP4 with an audio stream and no video
// stream at all — mediainfo.Probe reports an empty VideoCodec for it,
// which ApplyProfileFile must refuse (defense in depth: the HTTP plan
// already excludes audio-kind files by extension, but this package doesn't
// rely on that alone).
func synthMP4AudioOnly(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:a", "aac", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing audio-only clip: %v: %s", err, out)
	}
}

func requireKid3(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("kid3-cli"); err != nil {
		t.Skip("kid3-cli not installed")
	}
}

// videoStreams returns ffprobe's csv report of every stream's
// codec_name,codec_type,codec_tag_string, for asserting what a re-encode
// actually produced.
func probeStreams(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "stream=codec_type,codec_name,codec_tag_string",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	return string(out)
}

// TestApplyProfileFileReencodesToHEVC is the ordinary case: a real h264/AAC
// MP4 becomes hvc1-tagged HEVC in place, keeping its record id and path.
func TestApplyProfileFileReencodesToHEVC(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthMP4WithAudio(t, src)

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	out, err := ApplyProfileFile(ctx, s, lib, before.ID, testProfile(), false, "", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "applied" {
		t.Fatalf("status = %q, reason = %q — want applied", out.Status, out.Reason)
	}

	got := probeStreams(t, src)
	if !strings.Contains(got, "hevc,video,hvc1") {
		t.Errorf("video stream is not hvc1-tagged hevc: %q", got)
	}
	if !strings.Contains(got, "aac,audio") {
		t.Errorf("audio stream missing or not re-encoded to aac: %q", got)
	}

	after := oneFile(t, s)
	if after.ID != before.ID {
		t.Errorf("record id changed: %s -> %s", before.ID, after.ID)
	}
	if after.Path != "clip.mp4" {
		t.Errorf("path = %q, want clip.mp4 (a profile never changes the container)", after.Path)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, trash.Dir, "clip.mp4")); err != nil {
		t.Errorf("original should be retired into %s: %v", trash.Dir, err)
	}
}

// TestApplyProfileFileWiresOutputAndProgressHooks is job-queue item stage
// 5's plumbing claim: ApplyProfileOptions.OnOutput/OnProgress actually
// reach remux.Run's Spec, and OnProgress's duration is the same
// mediainfo.Probe result ApplyProfileFile already has in hand (finding 3)
// rather than something recomputed or left zero. The live-arrival timing
// (callbacks spread across the run, not delivered in one burst at exit) is
// already proved once, at the layer that actually owns it —
// internal/remux's TestRunReportsProgressBeforeExit — so this only checks
// that the wiring between the two packages is real.
func TestApplyProfileFileWiresOutputAndProgressHooks(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthMP4WithAudio(t, src)

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	tech, err := mediainfo.Probe(src)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if tech.Duration <= 0 {
		t.Fatalf("fixture has no probed duration, cannot assert against it")
	}

	var mu sync.Mutex
	var progressCalls int
	var lastDuration float64
	var lines []string
	out, err := ApplyProfileFile(ctx, s, lib, before.ID, testProfile(), false, "", ApplyProfileOptions{
		OnOutput: func(line string) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, line)
		},
		OnProgress: func(sec, duration float64) {
			mu.Lock()
			defer mu.Unlock()
			progressCalls++
			lastDuration = duration
		},
	})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "applied" {
		t.Fatalf("status = %q, reason = %q — want applied", out.Status, out.Reason)
	}
	if progressCalls == 0 {
		t.Fatal("OnProgress was never called — ffmpeg always flushes at least one progress block under -progress pipe:1, even on a near-instant encode")
	}
	if lastDuration != tech.Duration {
		t.Errorf("OnProgress duration = %v, want the probed clip duration %v", lastDuration, tech.Duration)
	}
	// The log opens with one line per stream and what the encode does to it.
	if len(lines) < 3 || lines[0] != "Streams:" ||
		lines[1] != "  Video 1: H.264, 160×120 (encode)" || !strings.HasPrefix(lines[2], "  Audio 1: AAC, ") ||
		!strings.HasSuffix(lines[2], "(encode)") {
		t.Errorf("log opens %q, want the Streams: block", lines[:min(3, len(lines))])
	}
}

// TestApplyProfileFileReencodesToH264 is the compatibility case the
// codec field exists for: a profile explicitly choosing h264 must
// actually select libx264 end to end (not just in Profile.Args()'s own
// unit test), and — unlike the h265 case above — must NOT carry the
// hvc1 tag, which only ever means anything for HEVC.
func TestApplyProfileFileReencodesToH264(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthMP4WithAudio(t, src)

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	profile := encodeprofile.Profile{
		Name: "test-h264", Codec: encodeprofile.CodecH264,
		CRF: 28, AudioBitrate: encodeprofile.AudioBitrate128,
	}
	out, err := ApplyProfileFile(ctx, s, lib, before.ID, profile, false, "", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "applied" {
		t.Fatalf("status = %q, reason = %q — want applied", out.Status, out.Reason)
	}

	got := probeStreams(t, src)
	if !strings.Contains(got, "h264,video,avc1") {
		t.Errorf("video stream is not avc1-tagged h264: %q", got)
	}
	if strings.Contains(got, "hvc1") || strings.Contains(got, "hevc") {
		t.Errorf("h264 output must never carry HEVC's tag or codec: %q", got)
	}

	after := oneFile(t, s)
	if after.ID != before.ID {
		t.Errorf("record id changed: %s -> %s", before.ID, after.ID)
	}
}

// TestApplyProfileFileConvertsMovToMp4 is the maintainer's own reported
// case: applying a profile to a .mov must not silently leave it a .mov —
// it converts to .mp4 as part of the same apply, since there is no
// additional cost once every byte of the picture is already being
// rewritten (see ApplyProfileFile's own doc comment).
func TestApplyProfileFileConvertsMovToMp4(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mov")
	synthMOVWithAudio(t, src)

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)
	if before.Path != "clip.mov" {
		t.Fatalf("fixture path = %q, want clip.mov", before.Path)
	}

	out, err := ApplyProfileFile(ctx, s, lib, before.ID, testProfile(), false, "", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "applied" {
		t.Fatalf("status = %q, reason = %q — want applied", out.Status, out.Reason)
	}
	if !out.Converted {
		t.Error("Converted = false, want true for a .mov source")
	}
	if out.Path != "clip.mp4" {
		t.Errorf("out.Path = %q, want clip.mp4", out.Path)
	}

	dst := filepath.Join(lib.Path, "clip.mp4")
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("clip.mp4 should exist: %v", err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("clip.mov should no longer exist at its original path: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, trash.Dir, "clip.mov")); err != nil {
		t.Errorf("original .mov should be retired into %s: %v", trash.Dir, err)
	}

	got := probeStreams(t, dst)
	if !strings.Contains(got, "hevc,video,hvc1") {
		t.Errorf("video stream is not hvc1-tagged hevc: %q", got)
	}
	if !strings.Contains(got, "aac,audio") {
		t.Errorf("audio stream missing or not carried across the conversion: %q", got)
	}

	// The record itself must reflect the new path while keeping its id —
	// the same MoveFile-then-RefreshFile contract ConvertMovFile's own
	// reindex uses, verified here at the db layer rather than just
	// trusting the outcome struct.
	after := oneFile(t, s)
	if after.ID != before.ID {
		t.Errorf("record id changed: %s -> %s", before.ID, after.ID)
	}
	if after.Path != "clip.mp4" {
		t.Errorf("record path = %q, want clip.mp4", after.Path)
	}
}

// TestApplyProfileFileRefusesMovConversionWhenMp4SiblingExists mirrors
// ConvertMovFile's identical "skipped" case, but as a refusal here since
// this path has no separate plan-then-apply step of its own to catch it
// first: a stray same-named .mp4 must not be silently overwritten, and
// the expensive re-encode must not even start over a doomed result.
func TestApplyProfileFileRefusesMovConversionWhenMp4SiblingExists(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mov")
	synthMOVWithAudio(t, src)
	if err := os.WriteFile(filepath.Join(lib.Path, "clip.mp4"), []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)
	beforeBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	out, err := ApplyProfileFile(ctx, s, lib, f.ID, testProfile(), false, "", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "refused" {
		t.Fatalf("status = %q, reason = %q — want refused (mp4 sibling already exists)", out.Status, out.Reason)
	}
	afterBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Error("a refused apply must leave the original byte-identical")
	}
}

// TestApplyProfileFileHandlesNoAudioStream confirms a video-only source is
// not refused — Args' unconditional "-c:a aac" must not error against a
// file with nothing to map it to.
func TestApplyProfileFileHandlesNoAudioStream(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthMP4VideoOnly(t, src)

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)

	out, err := ApplyProfileFile(ctx, s, lib, f.ID, testProfile(), false, "", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "applied" {
		t.Fatalf("status = %q, reason = %q — want applied", out.Status, out.Reason)
	}
	got := probeStreams(t, src)
	if !strings.Contains(got, "hevc,video,hvc1") {
		t.Errorf("video stream is not hvc1-tagged hevc: %q", got)
	}
}

// TestApplyProfileFileRefusesNoVideoStream is the defense-in-depth case
// the package doc names: an audio-only file must be refused, not silently
// produce an output with nothing in it.
func TestApplyProfileFileRefusesNoVideoStream(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthMP4AudioOnly(t, src)

	// A pure-audio .mp4 is still classified as a video-kind record by
	// extension (KindForExt), so it scans and ApplyProfileFile can be
	// reached directly with a real id.
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)
	beforeBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	out, err := ApplyProfileFile(ctx, s, lib, f.ID, testProfile(), false, "", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "refused" {
		t.Fatalf("status = %q, want refused (no video stream)", out.Status)
	}
	afterBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Error("a refused apply must leave the original byte-identical")
	}
}

// coverBytes returns every cover ffmpeg finds in path, as stored.
func coverBytes(t *testing.T, path string) (out [][]byte) {
	t.Helper()
	tech, err := mediainfo.Probe(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range tech.Streams {
		if st.Cover {
			b, err := exec.Command("ffmpeg", "-v", "error", "-i", path, "-map", fmt.Sprintf("0:v:%d", st.Ordinal),
				"-c", "copy", "-f", "image2pipe", "-").Output()
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, b)
		}
	}
	return out
}

// An encode keeps every cover byte for byte, whatever the container, and only
// ever encodes the real video.
func TestApplyProfileFileKeepsCovers(t *testing.T) {
	requireFFmpeg(t)
	requireKid3(t)
	t.Parallel()
	dir := t.TempDir()
	jpg, png := filepath.Join(dir, "a.jpg"), filepath.Join(dir, "b.png")
	run := func(t *testing.T, name string, args ...string) {
		t.Helper()
		if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, out)
		}
	}
	run(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=s=64x64:d=1", "-frames:v", "1", jpg)
	run(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=c=red:s=48x48:d=1", "-frames:v", "1", png)
	clip := filepath.Join(dir, "clip.mp4")
	synthMP4WithAudio(t, clip)
	mp4 := func(t *testing.T, path string) {
		run(t, "ffmpeg", "-v", "error", "-i", clip, "-i", jpg, "-i", png, "-map", "0", "-map", "1", "-map", "2", "-c", "copy",
			"-disposition:v:1", "attached_pic", "-disposition:v:2", "attached_pic", "-f", "mp4", path)
	}
	h265 := testProfile()
	h265.Codec = encodeprofile.CodecH265
	h264 := testProfile()
	h264.Codec = encodeprofile.CodecH264
	for _, c := range []struct {
		name, file, codec string
		build             func(*testing.T, string)
		profile           encodeprofile.Profile
		saveAsNew         bool
		covers            int
	}{
		{"mp4", "a.mp4", "hevc", mp4, h265, false, 2},
		{"mp4 as new", "a.mp4", "h264", mp4, h264, true, 2},
		{"mov", "a.mov", "hevc", mp4, h265, false, 2},
		{"mkv", "a.mkv", "hevc", func(t *testing.T, path string) {
			run(t, "ffmpeg", "-v", "error", "-i", clip, "-c", "copy",
				"-attach", jpg, "-metadata:s:t:0", "mimetype=image/jpeg", "-metadata:s:t:0", "filename=cover.jpg",
				"-attach", png, "-metadata:s:t:1", "mimetype=image/png", "-metadata:s:t:1", "filename=small_cover.png", path)
		}, h265, false, 2},
		{"picked thumbnail", "a.mp4", "hevc", func(t *testing.T, path string) {
			run(t, "ffmpeg", "-v", "error", "-i", clip, "-c", "copy", path)
			run(t, "kid3-cli", "-c", "set picture:"+jpg+" front", path)
		}, h265, false, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, lib := testSetup(t)
			ctx := context.Background()
			src := filepath.Join(lib.Path, c.file)
			c.build(t, src)
			want := coverBytes(t, src)
			if len(want) != c.covers {
				t.Fatalf("the test file has %d covers, want %d", len(want), c.covers)
			}
			if _, err := Scan(ctx, s, lib); err != nil {
				t.Fatal(err)
			}
			f := oneFile(t, s)
			var log []string
			out, err := ApplyProfileFile(ctx, s, lib, f.ID, c.profile, c.saveAsNew, "",
				ApplyProfileOptions{OnOutput: func(l string) { log = append(log, l) }})
			if err != nil || out.Status != "applied" {
				t.Fatalf("ApplyProfileFile: %+v, %v", out, err)
			}
			got := coverBytes(t, out.OutputAbs)
			if !slices.EqualFunc(got, want, bytes.Equal) {
				t.Errorf("%d covers came out, not the %d that went in", len(got), len(want))
			}
			tech, err := mediainfo.Probe(out.OutputAbs)
			if err != nil {
				t.Fatal(err)
			}
			if tech.VideoCodec != c.codec || tech.Width != 160 || tech.VideoStreamCount != 1+c.covers || tech.AudioCodec != "aac" ||
				tech.Streams[0].Type != "video" || tech.Streams[0].Cover {
				t.Errorf("result = %+v", tech.Streams)
			}
			if !strings.Contains(strings.Join(log, "\n"), "cover art (copy)") {
				t.Errorf("the log does not say the cover is kept: %q", log[:min(len(log), 6)])
			}
			rel, err := filepath.Rel(lib.Path, out.OutputAbs)
			if err != nil {
				t.Fatal(err)
			}
			if rec, ok, err := s.FileByLibraryPath(ctx, lib.ID, rel); err != nil || !ok || rec.Video == nil || rec.Video.CoverStream == nil {
				t.Errorf("the index does not know the cover: %+v, %v", rec.Video, err)
			}
		})
	}
}

// What an encode does with each picture in the file, and what it still refuses.
func TestPictureArgs(t *testing.T) {
	cover := func(n int, codec string) mediainfo.Stream {
		return mediainfo.Stream{Type: "video", Ordinal: n, Codec: codec, Cover: true}
	}
	video := func(n int) mediainfo.Stream { return mediainfo.Stream{Type: "video", Ordinal: n, Codec: "h264"} }
	chapters := cover(1, "mjpeg")
	chapters.ChapterPictures = true
	for _, c := range []struct {
		name    string
		streams []mediainfo.Stream
		mp4     bool
		want    string
	}{
		{"plain", []mediainfo.Stream{video(0)}, true, "-map 0:v:0||"},
		{"mp4 cover", []mediainfo.Stream{video(0), cover(1, "png")}, true, "-map 0:v:0||"},
		{"cover first", []mediainfo.Stream{cover(0, "mjpeg"), video(1)}, false,
			"-map 0:v:1 -map 0:v:0|-c:v:1 copy -tag:v:1 0 -disposition:v:1 attached_pic|"},
		{"second video", []mediainfo.Stream{video(0), video(1)}, false, "-map 0:v:0||"},
		{"cover only", []mediainfo.Stream{cover(0, "mjpeg")}, true, "||file has no video stream"},
		{"webp in an mkv", []mediainfo.Stream{video(0), cover(1, "webp")}, false,
			"||this file has a cover of a type an MP4 cannot hold (webp)"},
		{"chapter pictures", []mediainfo.Stream{video(0), chapters}, true,
			"||this file has chapter pictures that applying a profile would discard"},
	} {
		maps, covers, reason := pictureArgs(convert.EncodeFates(c.streams), c.mp4)
		if got := strings.Join(maps, " ") + "|" + strings.Join(covers, " ") + "|" + reason; got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// Chapter pictures are a track that an encode would drop, so the file is
// refused and stays as it is.
func TestApplyProfileFileRefusesChapterPictures(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=2",
		"-f", "lavfi", "-i", "testsrc2=size=64x64:rate=1:duration=2", "-map", "0", "-map", "1",
		"-c:v:0", "libx264", "-pix_fmt:v:0", "yuv420p", "-c:v:1", "mjpeg", "-pix_fmt:v:1", "yuvj420p", src).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// Make the second track the first one's chapter pictures: a tref at the end
	// of the first trak. moov is last, so nothing else moves.
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	tref := []byte("\x00\x00\x00\x14tref\x00\x00\x00\x0cchap\x00\x00\x00\x02")
	moov := bytes.LastIndex(b, []byte("moov")) - 4
	trak := moov + bytes.Index(b[moov:], []byte("trak")) - 4
	end := trak + int(binary.BigEndian.Uint32(b[trak:]))
	for _, at := range []int{moov, trak} {
		binary.BigEndian.PutUint32(b[at:], binary.BigEndian.Uint32(b[at:])+uint32(len(tref)))
	}
	b = slices.Concat(b[:end], tref, b[end:])
	if err := os.WriteFile(src, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	out, err := ApplyProfileFile(ctx, s, lib, oneFile(t, s).ID, testProfile(), false, "", ApplyProfileOptions{})
	if err != nil || out.Status != "refused" || !strings.Contains(out.Reason, "chapter pictures") {
		t.Fatalf("outcome = %+v, %v", out, err)
	}
	if after, err := os.ReadFile(src); err != nil || !bytes.Equal(b, after) {
		t.Error("a refused encode changed the file")
	}
}

// TestApplyProfileFileEncodesLegacyContainers is the
// encode-support-for-other-types item: a container outside the MP4 family
// is re-encoded to .mp4 (never muxed as one under its old extension),
// keeping its record id and retiring the original. Each case pairs the
// container with the codec its real files typically carry — the ones
// "Convert to MP4…" could never copy, which is why Encode is their path.
func TestApplyProfileFileEncodesLegacyContainers(t *testing.T) {
	requireFFmpeg(t)
	cases := []struct {
		ext   string
		codec []string
	}{
		{".avi", []string{"-c:v", "msmpeg4v3", "-c:a", "mp3"}},
		{".wmv", []string{"-c:v", "wmv2", "-c:a", "wmav2"}},
		{".flv", []string{"-c:v", "flv1", "-c:a", "mp3"}},
		{".mkv", []string{"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "ac3"}},
	}
	for _, c := range cases {
		t.Run(c.ext, func(t *testing.T) {
			s, lib := testSetup(t)
			ctx := context.Background()
			src := filepath.Join(lib.Path, "clip"+c.ext)
			args := append([]string{"-v", "error", "-y",
				"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=1",
				"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=1"},
				c.codec...)
			if out, err := exec.Command("ffmpeg", append(args, "-shortest", src)...).CombinedOutput(); err != nil {
				t.Skipf("synthesizing %s: %v: %s", c.ext, err, out)
			}
			if _, err := Scan(ctx, s, lib); err != nil {
				t.Fatal(err)
			}
			before := oneFile(t, s)

			out, err := ApplyProfileFile(ctx, s, lib, before.ID, testProfile(), false, "", ApplyProfileOptions{})
			if err != nil {
				t.Fatalf("ApplyProfileFile: %v", err)
			}
			if out.Status != "applied" {
				t.Fatalf("status = %q, reason = %q — want applied", out.Status, out.Reason)
			}
			if !out.Converted || out.Path != "clip.mp4" {
				t.Errorf("Converted = %v, Path = %q — want true, clip.mp4", out.Converted, out.Path)
			}
			dst := filepath.Join(lib.Path, "clip.mp4")
			got := probeStreams(t, dst)
			if !strings.Contains(got, "hevc,video,hvc1") || !strings.Contains(got, "aac,audio") {
				t.Errorf("streams = %q, want hvc1 hevc + aac", got)
			}
			// ffprobe's own format name, not the extension: the bytes
			// must be an MP4, whatever the file is called.
			fmtName, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=format_name",
				"-of", "csv=p=0", dst).Output()
			if err != nil || !strings.Contains(string(fmtName), "mp4") {
				t.Errorf("format = %q (%v), want an mp4", fmtName, err)
			}
			if _, err := os.Stat(filepath.Join(lib.Path, trash.Dir, "clip"+c.ext)); err != nil {
				t.Errorf("original should be retired into %s: %v", trash.Dir, err)
			}
			after := oneFile(t, s)
			if after.ID != before.ID || after.Path != "clip.mp4" {
				t.Errorf("record = %s %q, want id %s at clip.mp4", after.ID, after.Path, before.ID)
			}
		})
	}
}

// TestApplyProfileFileRefusesNonVideo keeps the one container refusal
// left: a file the index does not know as video at all.
func TestApplyProfileFileRefusesNonVideo(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	lib.Type = config.MediaTypeMixed
	ctx := context.Background()
	src := filepath.Join(lib.Path, "song.m4a")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "aac", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing m4a: %v: %s", err, out)
	}
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)
	out, err := ApplyProfileFile(ctx, s, lib, f.ID, testProfile(), false, "", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "refused" || out.Reason != "not a video file" {
		t.Fatalf("outcome = %q %q, want refused/not a video file", out.Status, out.Reason)
	}
}

// TestApplyProfileFileSaveAsNewForcesExtension: a typed name keeping a
// legacy container's extension would put MP4 bytes under ".avi" — the
// server corrects it rather than trusting the client's naming.
func TestApplyProfileFileSaveAsNewForcesExtension(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.avi")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=1",
		"-c:v", "mpeg4", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing avi: %v: %s", err, out)
	}
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)
	out, err := ApplyProfileFile(ctx, s, lib, f.ID, testProfile(), true, "renamed.avi", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "applied" || out.NewPath != "renamed.mp4" {
		t.Fatalf("outcome = %q %q NewPath=%q, want applied at renamed.mp4", out.Status, out.Reason, out.NewPath)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("save-as-new must leave the original in place: %v", err)
	}
}

func TestEncodeTarget(t *testing.T) {
	for _, c := range []struct {
		path, ext  string
		converting bool
	}{
		{"a.mp4", ".mp4", false},
		{"a.M4V", ".M4V", false},
		{"a.mov", ".mp4", true},
		{"a.MOV", ".mp4", true},
		{"a.avi", ".mp4", true},
		{"a.wmv", ".mp4", true},
		{"a.flv", ".mp4", true},
		{"a.mkv", ".mp4", true},
		{"a.webm", ".mp4", true},
		{"a.ts", ".mp4", true},
	} {
		if ext, conv := EncodeTarget(c.path); ext != c.ext || conv != c.converting {
			t.Errorf("EncodeTarget(%q) = %q, %v; want %q, %v", c.path, ext, conv, c.ext, c.converting)
		}
	}
	for _, c := range [][3]string{
		{"x.avi", ".mp4", "x.mp4"},
		{"x", ".mp4", "x.mp4"},
		{"x.MP4", ".mp4", "x.MP4"},
		{"x.m4v", ".mp4", "x.m4v"},
		{"x.mp4", ".m4v", "x.mp4"},
		{"x.mov", ".mp4", "x.mp4"},
	} {
		if got := withExt(c[0], c[1]); got != c[2] {
			t.Errorf("withExt(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

// TestApplyProfileFileRestoresRating confirms the Fixup re-applies a
// rating ffmpeg's mp4 muxer would otherwise silently drop across the
// re-encode — the same trap every other remux in this product works
// around (videocut, chapterwrite, convert).
func TestApplyProfileFileRestoresRating(t *testing.T) {
	requireFFmpeg(t)
	requireKid3(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthMP4WithAudio(t, src)
	if out, err := exec.Command("kid3-cli", "-c", "set rating 80", src).CombinedOutput(); err != nil {
		t.Fatalf("kid3-cli set rating: %v: %s", err, out)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	// Scan only discovers the file; metadata (including rating) is a
	// separate pass — the same two-step TestCutFileRestoresRating already
	// needs (videocut_test.go's identical note).
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2}); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)
	if f.Rating == nil || *f.Rating != 4 {
		t.Fatalf("rating did not extract as 4 stars before the apply: %+v", f.Rating)
	}

	out, err := ApplyProfileFile(ctx, s, lib, f.ID, testProfile(), false, "", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "applied" {
		t.Fatalf("status = %q, reason = %q — want applied", out.Status, out.Reason)
	}
	got := strings.TrimSpace(runOutput(t, "kid3-cli", "-c", "get rating", src))
	if got != "80" {
		t.Errorf("rating after apply = %q, want 80 (a remux drops it without the Fixup)", got)
	}
}

// TestApplyProfileFileSaveAsNew covers the encode UI overhaul's "Save as
// new" verb: the original is left completely untouched, keeps its own
// record, and a second record is minted for the new sibling file — the
// same shape as CutFile's own TestCutFileSaveAsNew, but exercised against
// this package's own independent commit branch (the tracker item's own
// decision: this is real new code, not a reused helper).
func TestApplyProfileFileSaveAsNew(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthMP4WithAudio(t, src)
	originalBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	out, err := ApplyProfileFile(ctx, s, lib, before.ID, testProfile(), true, "", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "applied" {
		t.Fatalf("status = %q, reason = %q — want applied", out.Status, out.Reason)
	}
	if out.NewID == "" || out.NewID == before.ID {
		t.Fatalf("save-as-new must mint a distinct second id, got %q", out.NewID)
	}
	wantPath := "clip (encoded).mp4"
	if out.NewPath != wantPath {
		t.Errorf("NewPath = %q, want %q", out.NewPath, wantPath)
	}
	if out.Converted {
		t.Error("Converted must stay false for save-as-new — that field only ever describes the in-place verb")
	}

	// The original is untouched: same bytes, same record, no trash entry.
	afterOriginalBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(originalBytes, afterOriginalBytes) {
		t.Error("save-as-new must leave the original file byte-identical")
	}
	if _, err := os.Stat(filepath.Join(lib.Path, trash.Dir)); !os.IsNotExist(err) {
		t.Error("save-as-new must not retire anything to trash")
	}
	after, ok := fileByID(t, s, before.ID)
	if !ok || after.Path != before.Path {
		t.Errorf("original record changed: %+v -> %+v (ok=%v)", before, after, ok)
	}

	newAbs := filepath.Join(lib.Path, wantPath)
	got := probeStreams(t, newAbs)
	if !strings.Contains(got, "hevc,video,hvc1") {
		t.Errorf("new file's video stream is not hvc1-tagged hevc: %q", got)
	}
	newRec, ok := fileByID(t, s, out.NewID)
	if !ok {
		t.Fatalf("new record %s should be indexed", out.NewID)
	}
	if newRec.Path != wantPath {
		t.Errorf("new record path = %q, want %q", newRec.Path, wantPath)
	}
}

// TestApplyProfileFileSaveAsNewExplicitFilename confirms a caller-supplied
// filename is honored verbatim (as a base name in the same directory)
// rather than always falling back to the generated "<name> (encoded)"
// default — the dashboard's editable filename field (decision 1 of the
// encode UI overhaul tracker item).
func TestApplyProfileFileSaveAsNewExplicitFilename(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthMP4WithAudio(t, src)

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	out, err := ApplyProfileFile(ctx, s, lib, before.ID, testProfile(), true, "renamed.mp4", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "applied" {
		t.Fatalf("status = %q, reason = %q — want applied", out.Status, out.Reason)
	}
	if out.NewPath != "renamed.mp4" {
		t.Errorf("NewPath = %q, want the caller-supplied \"renamed.mp4\"", out.NewPath)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, "renamed.mp4")); err != nil {
		t.Errorf("renamed.mp4 should exist: %v", err)
	}
}

// TestApplyProfileFileSaveAsNewConvertsMovToMp4 confirms save-as-new
// combines correctly with the automatic .mov->.mp4 conversion: the new
// sibling gets the .mp4 extension even though it was never given one
// explicitly, and — unlike the in-place verb's identically-named
// TestApplyProfileFileConvertsMovToMp4 — the original .mov is left
// completely alone rather than retired to trash.
func TestApplyProfileFileSaveAsNewConvertsMovToMp4(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mov")
	synthMOVWithAudio(t, src)
	originalBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	out, err := ApplyProfileFile(ctx, s, lib, before.ID, testProfile(), true, "", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "applied" {
		t.Fatalf("status = %q, reason = %q — want applied", out.Status, out.Reason)
	}
	wantPath := "clip (encoded).mp4"
	if out.NewPath != wantPath {
		t.Errorf("NewPath = %q, want %q", out.NewPath, wantPath)
	}
	afterOriginalBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("original .mov should still exist untouched: %v", err)
	}
	if !bytes.Equal(originalBytes, afterOriginalBytes) {
		t.Error("save-as-new must leave the original .mov byte-identical, not retire it")
	}
	if _, err := os.Stat(filepath.Join(lib.Path, trash.Dir)); !os.IsNotExist(err) {
		t.Error("save-as-new must not retire anything to trash, even when the source is a .mov")
	}
}

// TestApplyProfileFileSaveAsNewCollisionGetsSuffix confirms a name
// collision at the destination is resolved with a numeric suffix rather
// than a refusal — the same fsmove.Reserve behavior an ordinary upload's
// placement collision already gets, exercised here through the default
// "<name> (encoded)" naming.
func TestApplyProfileFileSaveAsNewCollisionGetsSuffix(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthMP4WithAudio(t, src)

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	// Written only after scanning clip.mp4, so it is never itself indexed
	// (a garbage placeholder scanned as a real record would derail the
	// rest of this test on an unrelated ffprobe failure) — it exists
	// purely to occupy the default save-as-new destination name.
	if err := os.WriteFile(filepath.Join(lib.Path, "clip (encoded).mp4"), []byte("taken"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := ApplyProfileFile(ctx, s, lib, before.ID, testProfile(), true, "", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "applied" {
		t.Fatalf("status = %q, reason = %q — want applied", out.Status, out.Reason)
	}
	if out.NewPath == "clip (encoded).mp4" {
		t.Error("colliding destination should have gotten a numeric suffix, not overwritten the existing file")
	}
	taken, err := os.ReadFile(filepath.Join(lib.Path, "clip (encoded).mp4"))
	if err != nil || string(taken) != "taken" {
		t.Error("the pre-existing colliding file must be left untouched")
	}
}

// TestApplyProfileFileCarriesEveryTrack: an encode keeps every audio track
// (each re-encoded to AAC, language intact) and every text subtitle track
// (as mov_text) — it used to keep only the first audio track and no
// subtitles at all. The scan also indexes the audio codecs the plan reads.
func TestApplyProfileFileCarriesEveryTrack(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	srt := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:00,900\nhello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(lib.Path, "clip.mkv")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000:duration=1",
		"-i", srt,
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:s",
		"-metadata:s:a:1", "language=fra", "-metadata:s:s:0", "language=eng",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a:0", "ac3", "-c:a:1", "aac", "-c:s", "srt",
		// No "-shortest": see TestConvertMovFileRemuxesMKV.
		src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing mkv: %v: %s", err, out)
	}
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 1}); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)
	full, ok, err := s.FileByLibraryPath(ctx, lib.ID, before.Path)
	if err != nil || !ok || full.Video == nil || len(full.Video.AudioTracks) != 2 ||
		full.Video.AudioTracks[0].Codec != "ac3" || full.Video.AudioTracks[1].Codec != "aac" ||
		full.Video.AudioTracks[1].Language != "fra" {
		t.Errorf("indexed video = %+v (%v), want audio_tracks ac3 + aac/fra", full.Video, err)
	}

	out, err := ApplyProfileFile(ctx, s, lib, before.ID, testProfile(), false, "", ApplyProfileOptions{})
	if err != nil {
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	if out.Status != "applied" || out.Notes != "" {
		t.Fatalf("outcome = %q %q notes=%q, want applied with nothing dropped", out.Status, out.Reason, out.Notes)
	}
	dst := filepath.Join(lib.Path, "clip.mp4")
	got := probeStreams(t, dst)
	if n := strings.Count(got, "aac,audio"); n != 2 {
		t.Errorf("streams = %q, want both audio tracks as aac", got)
	}
	if !strings.Contains(got, "mov_text,subtitle") {
		t.Errorf("streams = %q, want the subtitle carried as mov_text", got)
	}
	lang, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:1",
		"-show_entries", "stream_tags=language", "-of", "csv=p=0", dst).Output()
	if err != nil || strings.TrimSpace(string(lang)) != "fra" {
		t.Errorf("second audio track language = %q (%v), want fra", lang, err)
	}
}

// TestApplyProfileFileKeepsTranscript: this server's own transcript
// survives an encode *and* is still recognised as ours afterwards (its
// handler_name rides along), so transcribe/edit keep treating it as the
// transcript rather than a user's foreign track.
func TestApplyProfileFileKeepsTranscript(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthMP4WithAudio(t, src)
	if err := subwrite.Write(ctx, src, []subwrite.Cue{
		{Start: 0, End: 500 * time.Millisecond, Text: "hello"},
	}, subwrite.Options{Language: "en"}); err != nil {
		t.Fatalf("subwrite.Write: %v", err)
	}
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)
	out, err := ApplyProfileFile(ctx, s, lib, f.ID, testProfile(), false, "", ApplyProfileOptions{})
	if err != nil || out.Status != "applied" {
		t.Fatalf("ApplyProfileFile = %+v, %v", out, err)
	}
	tech, err := mediainfo.Probe(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(tech.Subtitles) != 1 || tech.Subtitles[0].Handler != subwrite.HandlerName || tech.Subtitles[0].Language != "eng" {
		t.Errorf("subtitles after encode = %+v, want our transcript (handler %q, eng)", tech.Subtitles, subwrite.HandlerName)
	}
}

// TestEncodeFatesAndArgs covers the two things an encode must drop — and
// name — because no MP4 can hold them, without needing a PGS source or a
// device's spatial-audio track to synthesize.
func TestEncodeFatesAndArgs(t *testing.T) {
	streams := []mediainfo.Stream{
		{Type: "video", Codec: "hevc", Width: 1920, Height: 1080},
		{Type: "audio", Codec: "aac", Channels: 2},
		{Type: "audio", Ordinal: 1, Codec: "none", Tag: "apac", Channels: 4},
		{Type: "audio", Ordinal: 2, Codec: "ac3", Channels: 6, Layout: "5.1"},
		{Type: "subtitle", Codec: "subrip", Language: "eng"},
		{Type: "subtitle", Ordinal: 1, Codec: "hdmv_pgs_subtitle"},
		{Type: "subtitle", Ordinal: 2, Codec: "mov_text"},
		{Type: "data", Codec: "none", Tag: "tmcd"},
	}
	fates := convert.EncodeFates(streams)
	wantLines := []string{
		"Video 1: HEVC, 1920×1080 (encode)",
		"Audio 1: AAC, stereo (encode)",
		"Audio 2: Apple spatial audio (APAC), 4 ch (dropped)",
		"Audio 3: AC-3, 5.1 (encode)",
		"Subtitle 1: SRT, eng (encode)",
		"Subtitle 2: PGS (bitmap) (dropped)",
		"Subtitle 3: text (copy)",
		"Data 1: unknown codec (tmcd) (dropped)",
	}
	if got := mediainfo.Lines(fates); strings.Join(got, "|") != strings.Join(wantLines, "|") {
		t.Errorf("lines =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(wantLines, "\n"))
	}
	got := strings.Join(encodeStreamArgs(fates), " ")
	want := "-map 0:a? -map 0:s? -map -0:a:1? -map -0:s:1? -c:s mov_text"
	if got != want {
		t.Errorf("args = %q, want %q", got, want)
	}
	note := mediainfo.DropNote(fates)
	for _, w := range []string{"Audio 2: Apple spatial audio (APAC), 4 ch (dropped)",
		"Subtitle 2: PGS (bitmap) (dropped)", "Kept Audio 1: AAC, stereo (encode); Audio 3: AC-3, 5.1 (encode)"} {
		if !strings.Contains(note, w) {
			t.Errorf("note = %q, want %q", note, w)
		}
	}
	// Only bitmap subtitles: mapped-then-excluded, and no mov_text encoder
	// asked for with nothing to encode.
	only := convert.EncodeFates([]mediainfo.Stream{{Type: "subtitle", Codec: "dvd_subtitle"}})
	if got := strings.Join(encodeStreamArgs(only), " "); got != "-map 0:s? -map -0:s:0?" {
		t.Errorf("bitmap-only args = %q", got)
	}
	if args := encodeStreamArgs(convert.EncodeFates(nil)); len(args) != 0 {
		t.Errorf("no streams: args %q, want none", args)
	}
}
