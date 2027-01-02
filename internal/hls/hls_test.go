package hls

import (
	"slices"
	"strings"
	"testing"
)

func TestPlanFor(t *testing.T) {
	// The three failure classes the stage 1 survey of the real library
	// found, plus the case that dominates it. See
	// TC-0083.
	cases := []struct {
		name         string
		video, audio string
		want         Plan
	}{
		{"container-only mkv h264/aac", "h264", "aac", Plan{Copy, Copy}},
		{"container-only flv h264/aac", "h264", "aac", Plan{Copy, Copy}},
		{"container-only h264/mp3", "h264", "mp3", Plan{Copy, Copy}},
		{"audio-only mp4 h264/ac3", "h264", "ac3", Plan{Copy, Encode}},
		{"audio-only mp4 h264/eac3", "h264", "eac3", Plan{Copy, Encode}},
		{"video hevc/aac, the dominant class", "hevc", "aac", Plan{Encode, Copy}},
		{"video avi mpeg4/mp3", "mpeg4", "mp3", Plan{Encode, Copy}},
		{"video wmv3/wmav2, both legacy", "wmv3", "wmav2", Plan{Encode, Encode}},
		{"silent video", "h264", "", Plan{Copy, Drop}},
		{"nothing extracted (a zero-byte file)", "", "", Plan{Drop, Drop}},
		{"unknown codec re-encodes rather than refusing", "someNewCodec", "aac", Plan{Encode, Copy}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := PlanFor(c.video, c.audio); got != c.want {
				t.Errorf("PlanFor(%q, %q) = %+v, want %+v", c.video, c.audio, got, c.want)
			}
		})
	}
}

// TestHEVCIsNeverCopied pins the reasoning that is easiest to "fix" by
// mistake. MPEG-TS carries HEVC perfectly well, so a reader checking this
// table against the container's capabilities would add it — but this code
// only ever runs for a file that already failed to play, and a stream copy
// of HEVC reproduces that failure exactly.
func TestHEVCIsNeverCopied(t *testing.T) {
	if p := PlanFor("hevc", "aac"); p.Video != Encode {
		t.Fatalf("HEVC video action = %v, want %v", p.Video, Encode)
	}
}

// TestCopyPathEmitsNoEncoderArgs is the verification the tracker item asks
// for by name: the container-only failure class must cost no encoding at
// all, only a demux and a remux.
func TestCopyPathEmitsNoEncoderArgs(t *testing.T) {
	o := Options{Src: "/lib/film.mkv", Dir: "/cache/s1", Duration: 3600, Plan: PlanFor("h264", "aac")}
	if !o.Plan.Lossless() {
		t.Fatalf("plan %+v should be lossless", o.Plan)
	}
	args := o.args(0)
	joined := strings.Join(args, " ")

	for _, banned := range []string{"libx264", "libx265", "aac", "-crf", "-preset", "-b:a", "-force_key_frames", "-pix_fmt"} {
		if slices.Contains(args, banned) {
			t.Errorf("copy path passed encoder argument %q: %s", banned, joined)
		}
	}
	if !slices.Contains(args, "copy") {
		t.Errorf("copy path did not stream-copy anything: %s", joined)
	}
	// Both streams, specifically: an audio-only re-encode would still be
	// "a copy" by the crude check above.
	if n := strings.Count(joined, " copy"); n != 2 {
		t.Errorf("expected both streams copied, got %d copy args: %s", n, joined)
	}
}

// TestAudioOnlyPathCopiesVideo covers the second-cheapest class: an AC-3
// soundtrack is re-encoded, the picture is not touched.
func TestAudioOnlyPathCopiesVideo(t *testing.T) {
	o := Options{Src: "/lib/film.mp4", Dir: "/cache/s1", Duration: 3600, Plan: PlanFor("h264", "ac3")}
	args := o.args(0)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "-c:v copy") {
		t.Errorf("video was not copied: %s", joined)
	}
	if !strings.Contains(joined, "-c:a aac") {
		t.Errorf("audio was not re-encoded: %s", joined)
	}
	if slices.Contains(args, "libx264") {
		t.Errorf("audio-only class invoked the video encoder: %s", joined)
	}
	if o.Plan.Lossless() {
		t.Error("an audio re-encode is not lossless")
	}
}

// TestSeekArgsOffsetTheTimeline guards the property that makes a restart
// invisible to the player: a run seeked into the middle of the file must
// place its output where it belongs on the timeline, not back at zero.
func TestSeekArgsOffsetTheTimeline(t *testing.T) {
	o := Options{Src: "/lib/film.mp4", Dir: "/cache/s1", Duration: 3600, Plan: PlanFor("hevc", "ac3")}

	first := o.args(0)
	if slices.Contains(first, "-ss") {
		t.Errorf("a run from the start should not seek: %v", first)
	}
	if !slices.Contains(first, "-start_number") || first[slices.Index(first, "-start_number")+1] != "0" {
		t.Errorf("first run should start numbering at 0: %v", first)
	}

	seek := o.args(7)
	want := "28" // 7 * SegmentDuration
	if i := slices.Index(seek, "-ss"); i < 0 || seek[i+1] != want {
		t.Errorf("seek to segment 7 should -ss %s: %v", want, seek)
	}
	if i := slices.Index(seek, "-output_ts_offset"); i < 0 || seek[i+1] != want {
		t.Errorf("seek to segment 7 should offset output timestamps by %s: %v", want, seek)
	}
	if i := slices.Index(seek, "-start_number"); i < 0 || seek[i+1] != "7" {
		t.Errorf("seek to segment 7 should number segments from 7: %v", seek)
	}
	// Without these the MPEG-TS muxer adds its own 1.4s head start on top
	// of the offset, and every restart lands slightly off the timeline.
	for _, flag := range []string{"-muxdelay", "-muxpreload"} {
		if i := slices.Index(seek, flag); i < 0 || seek[i+1] != "0" {
			t.Errorf("%s should be zeroed: %v", flag, seek)
		}
	}
}

// TestSegmentsAreWrittenAtomically guards the assumption the whole session
// rests on: a segment file appearing means it is complete.
func TestSegmentsAreWrittenAtomically(t *testing.T) {
	o := Options{Src: "/lib/film.mp4", Dir: "/cache/s1", Duration: 60, Plan: PlanFor("hevc", "aac")}
	joined := strings.Join(o.args(0), " ")
	if !strings.Contains(joined, "temp_file") {
		t.Errorf("segments must be renamed into place, not written in place: %s", joined)
	}
}

func TestPlaylist(t *testing.T) {
	if got := SegmentCount(0); got != 0 {
		t.Errorf("SegmentCount(0) = %d, want 0", got)
	}
	if got := SegmentCount(16); got != 4 {
		t.Errorf("SegmentCount(16) = %d, want 4", got)
	}
	if got := SegmentCount(16.5); got != 5 {
		t.Errorf("SegmentCount(16.5) = %d, want 5 (the remainder is its own segment)", got)
	}

	pl := Playlist(10)
	want := []string{
		"#EXTM3U",
		"#EXT-X-VERSION:3",
		"#EXT-X-PLAYLIST-TYPE:VOD",
		"#EXT-X-TARGETDURATION:4",
		"#EXT-X-MEDIA-SEQUENCE:0",
		"#EXTINF:4.000,",
		"0.ts",
		"#EXTINF:4.000,",
		"1.ts",
		"#EXTINF:2.000,", // the short tail
		"2.ts",
		"#EXT-X-ENDLIST",
		"",
	}
	got := strings.Split(pl, "\n")
	if !slices.Equal(got, want) {
		t.Errorf("Playlist(10) =\n%q\nwant\n%q", got, want)
	}
}

// TestPlaylistIsCheapForALongFile documents that the playlist is derived
// from the duration alone — a three-hour film costs no ffmpeg run and no
// file read to describe.
func TestPlaylistIsCheapForALongFile(t *testing.T) {
	pl := Playlist(3 * 60 * 60)
	if n := strings.Count(pl, ".ts\n"); n != 2700 {
		t.Errorf("a 3h film should have 2700 segments, got %d", n)
	}
	if !strings.HasSuffix(pl, "#EXT-X-ENDLIST\n") {
		t.Error("a VOD playlist must be closed with ENDLIST so the player never polls it")
	}
}

// TestResolutionCeilingAppliesOnlyToTheEncodePath guards a distinction
// that is easy to collapse: the ceiling exists so the *encoder* can keep
// ahead of the viewer, so a stream copy — which has no encoder to keep
// ahead — must never be downscaled. A 4K H.264 file in a container
// Firefox cannot demux is served at full resolution, losslessly.
func TestResolutionCeilingAppliesOnlyToTheEncodePath(t *testing.T) {
	enc := Options{Src: "/lib/uhd.mp4", Dir: "/c", Duration: 900, Plan: PlanFor("hevc", "aac")}
	if !slices.Contains(enc.args(0), "-vf") {
		t.Errorf("the re-encode path must fit the picture inside the ceiling: %v", enc.args(0))
	}
	if !strings.Contains(strings.Join(enc.args(0), " "), "min(if(gt(ih,iw),1080,1920),iw)") {
		t.Errorf("unexpected scale expression: %v", enc.args(0))
	}

	cp := Options{Src: "/lib/uhd.mkv", Dir: "/c", Duration: 900, Plan: PlanFor("h264", "aac")}
	if slices.Contains(cp.args(0), "-vf") {
		t.Errorf("a stream copy must not be scaled: %v", cp.args(0))
	}

	// And the audio-only class copies the picture, so it is not scaled
	// either — only the soundtrack is touched.
	audio := Options{Src: "/lib/uhd.mp4", Dir: "/c", Duration: 900, Plan: PlanFor("h264", "ac3")}
	if slices.Contains(audio.args(0), "-vf") {
		t.Errorf("an audio-only re-encode must not scale the picture: %v", audio.args(0))
	}
}

// TestCeilingIsAnOperatorKnob covers the one lever measured to matter on
// slow hardware: a machine that cannot hold realtime at 1080p can at 720p,
// and stage 4 made the ceiling settable for exactly that reason.
//
// Also pins the two properties that make lowering it safe: it never
// upscales (the scale filter is a min() on both axes, so a smaller source
// is untouched), and it applies only to the re-encode path — a 4K H.264 in
// a container the client cannot demux is still copied at full resolution,
// because that costs nothing to produce.
func TestCeilingIsAnOperatorKnob(t *testing.T) {
	encode := Plan{Video: Encode, Audio: Copy}

	t.Run("zero means the 1080p default", func(t *testing.T) {
		w, h := Options{Plan: encode}.Ceiling()
		if w != defaultMaxWidth || h != defaultMaxHeight {
			t.Errorf("Ceiling() = %dx%d, want %dx%d", w, h, defaultMaxWidth, defaultMaxHeight)
		}
	})

	t.Run("the configured ceiling reaches the scale filter", func(t *testing.T) {
		got := strings.Join(Options{
			Src: "in.mkv", Plan: encode, MaxWidth: 1280, MaxHeight: 720,
		}.args(0), " ")
		if !strings.Contains(got, "scale='min(if(gt(ih,iw),720,1280),iw)':'min(if(gt(ih,iw),1280,720),ih)'") {
			t.Errorf("args = %s, want a 720p scale filter", got)
		}
	})

	t.Run("the copy path is never scaled at all", func(t *testing.T) {
		got := strings.Join(Options{
			Src: "in.mkv", Plan: Plan{Video: Copy, Audio: Copy}, MaxWidth: 1280, MaxHeight: 720,
		}.args(0), " ")
		if strings.Contains(got, "scale") {
			t.Errorf("the copy path was given a scale filter: %s", got)
		}
	})
}

// TestCopyDrifts pins the keyframe spacings measured on 2026-10-11: x264's
// default keyint=250 drifts at 30 fps (8.33 s) and at 60 fps (4.17 s); a
// variable GOP that averages under a segment does not, even with one gap
// over it; a GOP longer than the probe window drifts.
func TestCopyDrifts(t *testing.T) {
	every := func(gop float64, n int) []float64 {
		var ks []float64
		for i := 0; i < n; i++ {
			ks = append(ks, 600+float64(i)*gop)
		}
		return ks
	}
	cases := []struct {
		name string
		ks   []float64
		want bool
	}{
		{"keyint 250 at 30 fps", every(250.0/30, 4), true},
		{"keyint 250 at 60 fps", every(250.0/60, 8), true},
		{"keyed every 2 s", every(2, 16), false},
		{"keyed exactly every segment", []float64{10.000000, 14.000000, 18.000001, 22.000000}, false},
		{"one long gap among scene cuts", []float64{0, 1.5, 3, 4.5, 11, 12.5, 14, 15.5, 17, 18.5, 20, 21.5, 23, 24.5, 26, 27.5}, false},
		{"one keyframe in the window", []float64{612.5}, true},
		{"none in the window", nil, true},
	}
	for _, c := range cases {
		if got := CopyDrifts(c.ks); got != c.want {
			t.Errorf("%s: CopyDrifts = %v, want %v", c.name, got, c.want)
		}
	}
}

// A rotated video cannot be copied into MPEG-TS, which has no display rotation:
// the copy plan becomes an encode, and nothing else changes.
func TestPlanWithRotation(t *testing.T) {
	copyPlan := PlanFor("h264", "ac3")
	if copyPlan.Video != Copy {
		t.Fatalf("setup: h264 should copy, got %v", copyPlan.Video)
	}
	for _, deg := range []int{90, -90, 180, -180, 270} {
		if got := copyPlan.WithRotation(deg); got.Video != Encode || got.Audio != copyPlan.Audio {
			t.Errorf("rotation %d: %+v, want the video encoded and the audio as it was", deg, got)
		}
	}
	for _, deg := range []int{0, 360, -360} {
		if got := copyPlan.WithRotation(deg); got != copyPlan {
			t.Errorf("rotation %d changed the plan: %+v", deg, got)
		}
	}
	if got := PlanFor("", "aac").WithRotation(90); got.Video != Drop {
		t.Errorf("a plan with no video gained one: %+v", got)
	}
}

// Only 8-bit 4:2:0 may be copied into a segment; anything else is a picture the
// device that fell back cannot show, so the copy becomes an encode.
func TestPlanWithPixFmt(t *testing.T) {
	copyPlan := PlanFor("h264", "aac")
	for _, pf := range []string{"", "unknown", "yuv420p", "yuvj420p"} {
		if got := copyPlan.WithPixFmt(pf); got != copyPlan {
			t.Errorf("pix_fmt %q changed the plan: %+v", pf, got)
		}
	}
	for _, pf := range []string{"yuv420p10le", "yuv420p12le", "yuv422p", "yuv422p10le", "yuv444p", "gbrp"} {
		got := copyPlan.WithPixFmt(pf)
		if got.Video != Encode || got.Audio != copyPlan.Audio {
			t.Errorf("pix_fmt %q: %+v, want the video encoded and the audio as it was", pf, got)
		}
	}
	// Rotation and pixel format compose in either order.
	for _, got := range []Plan{
		copyPlan.WithRotation(90).WithPixFmt("yuv420p"),
		copyPlan.WithPixFmt("yuv420p10le").WithRotation(0),
	} {
		if got.Video != Encode {
			t.Errorf("combined adjustment left %+v", got)
		}
	}
	if got := copyPlan.WithRotation(0).WithPixFmt("yuv420p"); got != copyPlan {
		t.Errorf("neutral facts changed the plan: %+v", got)
	}
	if got := PlanFor("", "aac").WithPixFmt("yuv420p10le"); got.Video != Drop {
		t.Errorf("a plan with no video gained one: %+v", got)
	}
	if got := PlanFor("hevc", "aac").WithPixFmt("yuv420p"); got.Video != Encode {
		t.Errorf("an encode plan changed: %+v", got)
	}
}
