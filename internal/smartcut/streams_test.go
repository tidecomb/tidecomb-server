package smartcut

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/keyframes"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// synthMultiStreamFixture builds a 12s h264 MP4 carrying everything a smart
// cut used to lose: a second audio track (French, titled), a mov_text
// track marked as this server's transcript, and embedded cover art. Cues
// sit at 0-2.5, 2.5-5 (straddles the 3.3 start the tests cut at), 5-7.5
// and 7.5-12.
func synthMultiStreamFixture(t *testing.T, dir, forcedKF string) string {
	t.Helper()
	srt := filepath.Join(dir, "in.srt")
	doc := "1\n00:00:00,000 --> 00:00:02,500\none\n\n" +
		"2\n00:00:02,500 --> 00:00:05,000\ntwo\n\n" +
		"3\n00:00:05,000 --> 00:00:07,500\nthree\n\n" +
		"4\n00:00:07,500 --> 00:00:12,000\nfour\n\n"
	if err := os.WriteFile(srt, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	cover := filepath.Join(dir, "cover.jpg")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi",
		"-i", "color=red:size=160x120:d=1", "-frames:v", "1", cover).CombinedOutput(); err != nil {
		t.Skipf("synthesizing cover: %v: %s", err, out)
	}
	src := filepath.Join(dir, "multi.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=12",
		"-i", srt, "-i", cover,
		"-map", "0", "-map", "1", "-map", "2", "-map", "3", "-map", "4",
		"-force_key_frames", forcedKF,
		"-c:v:0", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p",
		"-c:v:1", "mjpeg", "-disposition:v:1", "attached_pic",
		"-c:a", "aac", "-c:s", "mov_text",
		"-metadata:s:a:1", "language=fra", "-metadata:s:a:1", "title=Commentary",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:0", "handler_name="+subwrite.HandlerName,
		src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing fixture: %v: %s", err, out)
	}
	return src
}

// assertEveryStreamKept checks a cut of [3.3, 7.3) out of
// synthMultiStreamFixture: both audio tracks with their identity, the
// transcript track with its handler and re-timed cues, and the cover.
func assertEveryStreamKept(t *testing.T, dst string) {
	t.Helper()
	tech, err := mediainfo.Probe(dst)
	if err != nil {
		t.Fatalf("probing result: %v", err)
	}
	if got := countStreams(tech.Streams); got != (streamCounts{audio: 2, subtitles: 1, cover: true}) {
		t.Fatalf("result streams = %+v, want 2 audio, 1 subtitle, cover", got)
	}
	var second, sub mediainfo.Stream
	for _, st := range tech.Streams {
		if st.Type == "audio" && st.Ordinal == 1 {
			second = st
		}
		if st.Type == "subtitle" {
			sub = st
		}
	}
	if second.Language != "fra" || second.Title != "Commentary" {
		t.Errorf("second audio = %q/%q, want fra/Commentary", second.Language, second.Title)
	}
	if sub.Language != "eng" || sub.Handler != subwrite.HandlerName {
		t.Errorf("subtitle = %q/%q, want eng/%q — our transcript must still read as ours", sub.Language, sub.Handler, subwrite.HandlerName)
	}
	cues, err := subtitleCues(context.Background(), dst, 0)
	if err != nil {
		t.Fatal(err)
	}
	// "two" straddles the 3.3 start: trimmed to it, not lost.
	want := []subwrite.Cue{
		{Start: 0, End: 1700 * time.Millisecond, Text: "two"},
		{Start: 1700 * time.Millisecond, End: 4 * time.Second, Text: "three"}, // clipped at the 7.3 end
	}
	if len(cues) < 2 || cues[0] != want[0] || cues[1] != want[1] {
		t.Errorf("cues = %+v, want %+v first", cues, want)
	}
}

// A .mov, which ffmpeg gives no cover, keeps everything too, on every path: with
// both ends re-encoded, and with none.
func TestWriteMovKeepsEveryStream(t *testing.T) {
	requireTools(t)
	dir := t.TempDir()
	made := synthMultiStreamFixture(t, dir, "0,2.0,4.0,6.0,8.0,10.0")
	src := filepath.Join(dir, "multi.mov")
	if err := os.Rename(made, src); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "cut.mov")
	if _, err := Write(context.Background(), src, dst, videocut.Range{Start: 3.3, End: 7.3}, testProfile, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	assertEveryStreamKept(t, dst)

	whole := filepath.Join(dir, "whole.mov")
	if _, err := Write(context.Background(), src, whole, videocut.Range{Start: 2, End: 6}, testProfile, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	tech, err := mediainfo.Probe(whole)
	if err != nil {
		t.Fatal(err)
	}
	if got := countStreams(tech.Streams); got != (streamCounts{audio: 2, subtitles: 1, cover: true}) {
		t.Errorf("cut on keyframes: %+v", got)
	}
}

// A cut drops the chapters, so their pictures go too. They are not a cover, and
// must not become one, or a second video.
func TestWriteDropsChapterPictures(t *testing.T) {
	requireTools(t)
	src := filepath.Join(t.TempDir(), "a.mp4")
	mtest.ChapterPicturesMP4(t, src)
	for name, r := range map[string]videocut.Range{"smart": {Start: 1.5, End: 4.5}, "on keyframes": {Start: 1, End: 4}} {
		dst := filepath.Join(filepath.Dir(src), name+".mp4")
		if _, err := Write(context.Background(), src, dst, r, testProfile, WriteOptions{}); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		tech, err := mediainfo.Probe(dst)
		if err != nil {
			t.Fatal(err)
		}
		if tech.VideoStreamCount != 1 || tech.VideoCodec != "h264" {
			t.Errorf("%s: streams %+v", name, tech.Streams)
		}
	}
}

func TestWriteConcatKeepsEveryStream(t *testing.T) {
	requireTools(t)
	dir := t.TempDir()
	src := synthMultiStreamFixture(t, dir, "0,2.0,4.0,6.0,8.0,10.0")
	r := videocut.Range{Start: 3.3, End: 7.3}
	kf, err := keyframes.Index(context.Background(), src, keyframes.Window{})
	if err != nil {
		t.Fatal(err)
	}
	if p := PlanCut(r, kf); p.WholeEncode || !p.HeadEncode || !p.TailEncode {
		t.Fatalf("range must take the concat path; got %+v against %v", p, kf)
	}
	var log []string
	dst := filepath.Join(dir, "cut.mp4")
	plan, err := Write(context.Background(), src, dst, r, testProfile,
		WriteOptions{OnOutput: func(l string) { log = append(log, l) }})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if plan.WholeEncode {
		t.Fatalf("an H.264 source must keep the concat plan; got %+v", plan)
	}
	if plan.Notes != "" {
		t.Errorf("Notes = %q, want none — nothing was dropped", plan.Notes)
	}
	assertEveryStreamKept(t, dst)
	if !strings.Contains(strings.Join(log, "\n"), "Streams:\n  Video 1: H.264, 320×240 (encode)") {
		t.Errorf("log does not open with the Streams block:\n%s", strings.Join(log, "\n"))
	}
	if left := scratchLeftBehind(t, dir); len(left) > 0 {
		t.Errorf("scratch files left behind: %v", left)
	}
}

// TestWriteNamesAnEmptySubtitleTrack: a track with no cue inside the range
// is dropped and named, not written empty.
func TestWriteNamesAnEmptySubtitleTrack(t *testing.T) {
	requireTools(t)
	dir := t.TempDir()
	src := synthMultiStreamFixture(t, dir, "0,10.0")
	r := videocut.Range{Start: 10.5, End: 11.5} // inside "four" only...
	sp, err := planStreams(context.Background(), src, dir, videocut.Range{Start: 12, End: 13}, mustProbe(t, src).Streams, &scratchFiles{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sp.subs) != 0 {
		t.Fatalf("subs = %+v, want none past the last cue", sp.subs)
	}
	if note := mediainfo.DropNote(sp.fates); !strings.Contains(note, "(dropped) — none of its cues fall inside the cut") {
		t.Errorf("note = %q", note)
	}
	// ...while a range that does reach a cue keeps the track.
	var scratch scratchFiles
	defer scratch.cleanup()
	sp, err = planStreams(context.Background(), src, dir, r, mustProbe(t, src).Streams, &scratch)
	if err != nil {
		t.Fatal(err)
	}
	if len(sp.subs) != 1 {
		t.Errorf("subs = %d, want 1", len(sp.subs))
	}
}

func mustProbe(t *testing.T, path string) *mediainfo.Tech {
	t.Helper()
	tech, err := mediainfo.Probe(path)
	if err != nil {
		t.Fatal(err)
	}
	return tech
}

// TestPlanStreamsDropsWhatNoMP4Holds is Encode's rule, reached without a
// real spatial-audio track: apac and a bitmap subtitle are dropped and
// named, the rest kept. Pure — no subtitle track is kept, so no ffmpeg.
func TestPlanStreamsDropsWhatNoMP4Holds(t *testing.T) {
	streams := []mediainfo.Stream{
		{Type: "video", Codec: "hevc", Width: 1920, Height: 1080},
		{Type: "audio", Codec: "aac", Channels: 2},
		{Type: "audio", Ordinal: 1, Codec: "none", Tag: "apac", Channels: 4},
		{Type: "subtitle", Codec: "hdmv_pgs_subtitle"},
		{Type: "data", Codec: "none", Tag: "mebx"},
	}
	sp, err := planStreams(context.Background(), "", t.TempDir(), videocut.Range{Start: 0, End: 1}, streams, &scratchFiles{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sp.audio) != 1 || sp.audio[0].Ordinal != 0 {
		t.Errorf("audio kept = %+v, want only Audio 1", sp.audio)
	}
	if got := strings.Join(sp.audioMaps(), " "); got != "-map 0:a:0" {
		t.Errorf("audio maps = %q", got)
	}
	note := mediainfo.DropNote(sp.fates)
	for _, w := range []string{"Audio 2: Apple spatial audio (APAC), 4 ch (dropped)",
		"Subtitle 1: PGS (bitmap) (dropped)", "Kept Audio 1: AAC, stereo (copy)"} {
		if !strings.Contains(note, w) {
			t.Errorf("note = %q, want %q", note, w)
		}
	}
}

func TestClipCues(t *testing.T) {
	s := time.Second
	cues := []subwrite.Cue{
		{Start: 0, End: 1 * s, Text: "before"},
		{Start: 1 * s, End: 3 * s, Text: "straddles start"},
		{Start: 4 * s, End: 5 * s, Text: "inside"},
		{Start: 5 * s, End: 8 * s, Text: "straddles end"},
		{Start: 6 * s, End: 7 * s, Text: "at end"},
	}
	got := clipCues(cues, videocut.Range{Start: 2, End: 6})
	want := []subwrite.Cue{
		{Start: 0, End: 1 * s, Text: "straddles start"},
		{Start: 2 * s, End: 3 * s, Text: "inside"},
		{Start: 3 * s, End: 4 * s, Text: "straddles end"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("cue %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// The edges of a rotated source are encoded from the coded pixels and the
// rotation goes back on the joined video; an unrotated source gets neither.
func TestRotationArgs(t *testing.T) {
	for _, deg := range []int{90, -90, 180, -180, 270} {
		p := streamPlan{rotation: deg}
		if got := p.decodeArgs(); len(got) != 1 || got[0] != "-noautorotate" {
			t.Errorf("rotation %d: decode args %v", deg, got)
		}
		want := []string{"-display_rotation", strconv.Itoa(deg)}
		if got := p.rotationArgs(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
			t.Errorf("rotation %d: args %v, want %v", deg, got, want)
		}
	}
	for _, deg := range []int{0, 360} {
		p := streamPlan{rotation: deg}
		if p.decodeArgs() != nil || p.rotationArgs() != nil {
			t.Errorf("rotation %d should add nothing", deg)
		}
	}
}

// An encode of a stretch with no frame in it leaves a zero-byte file, which is
// how a head shorter than a frame is recognised.
func TestVideoPacketsOfAnEmptySegment(t *testing.T) {
	p := filepath.Join(t.TempDir(), "empty.ts")
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if n, err := videoPackets(context.Background(), p); err != nil || n != 0 {
		t.Errorf("videoPackets(empty file) = %d, %v; want 0, nil", n, err)
	}
	if _, err := videoPackets(context.Background(), filepath.Join(t.TempDir(), "missing.ts")); err == nil {
		t.Error("a missing file should be an error, not an empty head")
	}
}
