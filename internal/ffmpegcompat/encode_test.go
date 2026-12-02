package ffmpegcompat

import (
	"context"
	"fmt"
	"math"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

var (
	h264 = []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "20", "-pix_fmt", "yuv420p"}
	aac  = []string{"-c:a", "aac"}
)

// encodeClips are the inputs an Encode is applied to: the containers and codec
// mixes a library really holds. Add a row for a file that surprised us.
var encodeClips = []clip{
	{name: "mp4-h264-aac", ext: ".mp4", vargs: h264, aargs: aac},
	{name: "mp4-hevc-aac", ext: ".mp4", aargs: aac,
		vargs: []string{"-c:v", "libx265", "-preset", "veryfast", "-crf", "22", "-pix_fmt", "yuv420p", "-tag:v", "hvc1", "-x265-params", "pools=4"}},
	{name: "mp4-h264-10bit", ext: ".mp4", aargs: aac,
		vargs: []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "20", "-pix_fmt", "yuv420p10le"}},
	{name: "mp4-h264-422", ext: ".mp4", aargs: aac,
		vargs: []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "20", "-pix_fmt", "yuv422p"}},
	{name: "mov-h264-aac", ext: ".mov", vargs: h264, aargs: aac},
	{name: "mkv-h264-2audio-subs", ext: ".mkv", vargs: h264, aargs: aac, audios: 2, subs: true},
	{name: "avi-mpeg4-mp3", ext: ".avi", vargs: []string{"-c:v", "mpeg4", "-q:v", "3"}, aargs: []string{"-c:a", "libmp3lame"}},
	{name: "mp4-h264-no-audio", ext: ".mp4", vargs: h264, noAudio: true},
}

var encodeProfiles = []encodeprofile.Profile{
	{Name: "h265", Codec: encodeprofile.CodecH265, CRF: 28, AudioBitrate: encodeprofile.AudioBitrate128},
	{Name: "h264", Codec: encodeprofile.CodecH264, CRF: 23, AudioBitrate: encodeprofile.AudioBitrate128},
}

// TestEncode applies each profile to each clip through the real
// scan.ApplyProfileFile (library, index, trash and all), then judges the result:
// the right codec and tag, no decode warnings, the source's duration and frame
// count, every audio and subtitle track still there, and the picture close to
// the original's.
func TestEncode(t *testing.T) {
	requireFFmpeg(t)
	for _, c := range encodeClips {
		for _, p := range encodeProfiles {
			c, p := c, p
			t.Run(c.name+"/"+p.Name, func(t *testing.T) {
				t.Parallel()
				encodeCase(t, c, p)
			})
		}
	}
}

func encodeCase(t *testing.T, c clip, p encodeprofile.Profile) {
	if !hasEncoder(map[encodeprofile.Codec]string{encodeprofile.CodecH265: "libx265", encodeprofile.CodecH264: "libx264"}[p.Codec]) {
		t.Skip("encoder missing")
	}
	ctx := context.Background()
	store := mtest.Store(t)
	lib := config.Library{ID: "videos", Name: "videos", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	src, err := c.synth(lib.Path)
	if err != nil {
		t.Skipf("could not make %s: %v", c.name, err)
	}
	before, _ := streamCounts(src)
	want := frameCount(t, src)

	if _, err := scan.Scan(ctx, store, lib); err != nil {
		t.Fatal(err)
	}
	files, err := store.SearchFiles(ctx, "", nil, "", 0, 0)
	if err != nil || len(files) != 1 {
		t.Fatalf("index: %v, %d files", err, len(files))
	}
	out, err := scan.ApplyProfileFile(ctx, store, lib, files[0].ID, p, false, "", scan.ApplyProfileOptions{})
	key := fmt.Sprintf("encode %s %s", c.name, p.Name)
	rec := map[string]any{"kind": "encode", "source": c.name, "profile": p.Name}
	if err != nil {
		rec["outcome"] = "error"
		record(key, rec)
		t.Fatalf("ApplyProfileFile: %v", err)
	}
	rec["outcome"] = out.Status
	if out.Status != "applied" {
		record(key, rec)
		t.Fatalf("status %q: %s", out.Status, out.Reason)
	}
	dst := out.OutputAbs
	wantCodec, wantTag := "hevc", "hvc1"
	if p.Codec == encodeprofile.CodecH264 {
		wantCodec, wantTag = "h264", "avc1"
	}
	gotCodec, gotTag := probeField(dst, "v:0", "codec_name"), probeField(dst, "v:0", "codec_tag_string")
	rec["video"], rec["tag"] = gotCodec, gotTag
	if gotCodec != wantCodec || gotTag != wantTag {
		t.Errorf("video is %s/%s, want %s/%s", gotCodec, gotTag, wantCodec, wantTag)
	}
	if w, derr := decodeWarnings(dst); w != "" || derr != nil {
		rec["decode"] = "warnings"
		t.Errorf("result does not decode cleanly: %v %s", derr, w)
	}
	after, _ := streamCounts(dst)
	rec["audio"], rec["subs"] = after["audio"], after["subtitle"]
	if after["audio"] != before["audio"] || after["subtitle"] != before["subtitle"] || after["video"] != 1 {
		t.Errorf("streams %v, source had %v: a track was lost or added", after, before)
	}
	got := frameCount(t, dst)
	rec["frames"] = got
	if d := got - want; d < -1 || d > 1 {
		t.Errorf("%d frames, source had %d", got, want)
	}
	if d := math.Abs(duration(dst) - duration(out.OriginalAbs)); d > 0.2 {
		t.Errorf("duration differs from the source by %.2fs", d)
	}
	// The mean, not the worst frame: x264 leaves a few frames of some inputs
	// near 22 dB at these CRFs whatever the container, which is the encoder's
	// doing. A wrong picture or a shifted frame sends the mean down by far more.
	_, mean, _, err := psnrOnTimeline(dst, out.OriginalAbs, 0, float64(c.seconds()))
	if err != nil {
		t.Errorf("%v", err)
	} else {
		rec["psnr_mean_over_30"] = mean >= 30
		if mean < 30 {
			t.Errorf("mean PSNR against the original is %.1f dB (floor 30)", mean)
		}
	}
	record(key, rec)
}

func frameCount(t *testing.T, path string) int {
	t.Helper()
	h, err := frameHashes(path, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return len(h)
}
