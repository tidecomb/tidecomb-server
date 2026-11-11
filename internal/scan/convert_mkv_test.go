package scan

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
)

// These prove ConvertContainers carries subtitle tracks across a container
// change (finding 5), using .mkv inputs. No shipped caller offers .mkv to
// `tidecomb convert` — cli/convert.go's own convertVideoExts stays {".avi"},
// because MKV already carries ratings and tags natively (the reason
// ConvertContainers exists at all does not apply to it) — but MKV is the
// only synthesizable container that can carry a genuine text subtitle
// codec other than mov_text (subrip), which is what proves the "-c:s
// mov_text" transcode actually runs rather than merely copying a track
// that was mov_text already. That makes it the right fixture for this
// specific regression even though it is not, and is not becoming, a
// convert.go source extension. See internal/convert/policy_test.go for the
// bitmap-drop half: no bitmap subtitle fixture (PGS/VobSub) can be
// synthesized on this machine at all (stage 1 of the tracker's
// enhance-subtitles item hit the same wall), so that half is covered at
// the Go level instead of with a muxed fixture.

// synthMKVWithSubtitle writes a real .mkv carrying video, audio, and one
// subrip text subtitle stream — ordinary Matroska, not a special case.
func synthMKVWithSubtitle(t *testing.T, path, srtPath string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=15:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-i", srtPath,
		"-map", "0:v", "-map", "1:a", "-map", "2:s",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-c:s", "srt",
		"-f", "matroska", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing an mkv with a subtitle track: %v: %s", err, out)
	}
}

const testSRTContent = "1\n00:00:00,000 --> 00:00:00,500\nhello\n\n2\n00:00:00,500 --> 00:00:01,000\nworld\n"

// TestConvertContainersCarriesMkvSubtitleAsMovText is finding 5 end to end:
// before this stage, convert.Plan.Args never mapped a subtitle stream at
// all, so an MKV converted through `tidecomb convert`'s own engine lost its
// subtitle track silently. The engine now carries it across, transcoded
// to mov_text (MP4-family's native text-subtitle codec) since Matroska's
// own subrip codec cannot be muxed into an MP4 directly.
func TestConvertContainersCarriesMkvSubtitleAsMovText(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	lib := config.Library{ID: "v", Path: dir, Type: config.MediaTypeVideo}

	srt := filepath.Join(dir, "cues.srt")
	if err := os.WriteFile(srt, []byte(testSRTContent), 0o644); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "clip.mkv")
	synthMKVWithSubtitle(t, src, srt)

	res, err := ConvertContainers(context.Background(), nil, lib,
		ConvertOptions{Exts: []string{".mkv"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Converted != 1 || res.Failed != 0 || res.Refused != 0 {
		t.Fatalf("result: %+v", res)
	}

	dst := filepath.Join(dir, "clip.mp4")
	streams, err := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "stream=codec_type,codec_name", "-of", "csv=p=0", dst).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", dst, err)
	}
	if !strings.Contains(string(streams), "mov_text,subtitle") {
		t.Errorf("subtitle track missing or not transcoded to mov_text: %q", string(streams))
	}

	out, err := exec.Command("ffmpeg", "-v", "error", "-i", dst,
		"-map", "0:s:0", "-f", "srt", "-").Output()
	if err != nil {
		t.Fatalf("extracting subtitle track from %s: %v", dst, err)
	}
	got := string(out)
	if !strings.Contains(got, "hello") || !strings.Contains(got, "world") {
		t.Errorf("converted file lost the transcript text: %q", got)
	}
}
