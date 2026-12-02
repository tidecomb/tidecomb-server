package ffmpegcompat

import (
	"fmt"
	"math"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/hls"
)

// hlsClips are the sources a browser or app is sent as HLS segments, one per
// way the server handles a file: stream copy of both tracks, a copy of video
// with the audio re-encoded, and a full re-encode (what an HEVC or odd-codec
// file gets).
var hlsClips = []clip{
	{name: "mkv-h264-aac-copy", ext: ".mkv", vargs: append([]string{"-g", "50"}, h264...), aargs: aac, secs: 30},
	{name: "mp4-h264-ac3-audio-encode", ext: ".mp4", vargs: append([]string{"-g", "50"}, h264...), aargs: []string{"-c:a", "ac3"}, secs: 30},
	{name: "mp4-hevc-aac-video-encode", ext: ".mp4", aargs: aac, secs: 30,
		vargs: []string{"-c:v", "libx265", "-preset", "veryfast", "-crf", "22", "-pix_fmt", "yuv420p", "-tag:v", "hvc1", "-x265-params", "pools=4:keyint=50:min-keyint=50"}},
	{name: "avi-mpeg4-mp3-encode", ext: ".avi", vargs: []string{"-c:v", "mpeg4", "-q:v", "3", "-g", "50"}, aargs: []string{"-c:a", "libmp3lame"}, secs: 30},
	{name: "mp4-h264-10bit-encode", ext: ".mp4", aargs: aac, secs: 30,
		vargs: []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "20", "-g", "50", "-pix_fmt", "yuv420p10le"}},
	// An AVI with B-frames is the case that once produced sound over a black
	// rectangle (see the hls package's own test): kept here so a new ffmpeg
	// cannot bring it back.
	{name: "avi-h264-bframes-copy", ext: ".avi", vargs: []string{"-c:v", "libx264", "-preset", "medium", "-bf", "3", "-g", "50", "-crf", "20", "-pix_fmt", "yuv420p"},
		aargs: []string{"-c:a", "libmp3lame"}, secs: 30,
		gap: "an AVI with B-frames has no usable timestamps, so a copied segment's are guessed: dts go backwards and the picture is a frame or two out"},
}

// TestHLS plays each clip through a real hls.Session: the first segments in
// order, then a seek far into the file. Each segment must decode without a
// warning, carry the source's picture size and an audio track, start where the
// timeline says it does, and show the source's own pictures for its stretch.
func TestHLS(t *testing.T) {
	requireFFmpeg(t)
	for _, c := range hlsClips {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			src, err := c.synth(dir)
			if err != nil {
				t.Skipf("could not make %s: %v", c.name, err)
			}
			vc, ac := probeField(src, "v:0", "codec_name"), probeField(src, "a:0", "codec_name")
			plan := hls.PlanFor(vc, ac)
			sess, err := hls.New(contextBG(), hls.Options{Src: src, Dir: filepath.Join(dir, "session"), Duration: duration(src), Plan: plan})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			problems := 0
			fail := func(format string, args ...any) {
				problems++
				if c.gap != "" {
					t.Logf("known gap (%s): "+format, append([]any{c.gap}, args...)...)
					return
				}
				t.Errorf(format, args...)
			}
			planName := fmt.Sprintf("video=%s audio=%s", plan.Video, plan.Audio)
			size := probeField(src, "v:0", "width") + "x" + probeField(src, "v:0", "height")

			for _, n := range []int{0, 1, 2, 5} { // 5 is a seek: nothing before it was played
				key := fmt.Sprintf("hls %s segment %d", c.name, n)
				rec := map[string]any{"kind": "hls", "source": c.name, "segment": n, "plan": planName}
				path, err := sess.Segment(contextBG(), n)
				if err != nil {
					rec["outcome"] = "error"
					record(key, rec)
					fail("segment %d: %v", n, err)
					continue
				}
				rec["outcome"] = "ok"
				if w, derr := decodeWarnings(path); w != "" || derr != nil {
					rec["outcome"] = "warns"
					fail("segment %d does not decode cleanly: %v %s", n, derr, w)
				}
				if got := probeField(path, "v:0", "width") + "x" + probeField(path, "v:0", "height"); got != size {
					rec["outcome"] = "wrong size"
					fail("segment %d is %s, want %s (a track with no picture reports a codec but no size)", n, got, size)
				}
				if probeField(path, "a:0", "codec_name") == "" {
					rec["outcome"] = "no audio"
					fail("segment %d has no audio", n)
				}
				start := float64(n) * hls.SegmentDuration
				first := firstPTS(t, path)
				if math.Abs(first-start) > 0.5 {
					rec["outcome"] = "off timeline"
					fail("segment %d starts at %.2fs, want %.2fs", n, first, start)
				}
				// The pictures themselves. A copied segment starts on a keyframe
				// the source made, a re-encoded one at the cut point; either way
				// it must be the source's picture for that stretch, so compare
				// from the segment's own start.
				if min, _, err := minPSNR(path, src, start, hls.SegmentDuration-0.5, dir); err != nil {
					fail("segment %d: %v", n, err)
				} else {
					rec["psnr_over_20"] = min >= 20
					if min < 20 {
						rec["outcome"] = "wrong picture"
						fail("segment %d: worst frame is %.1f dB from the source (floor 20)", n, min)
					}
				}
				record(key, rec)
			}
			if c.gap != "" && problems == 0 {
				t.Errorf("this clip is pinned as a known gap (%s) but played cleanly: unpin it", c.gap)
			}
		})
	}
}
