package ffmpegcompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/loudness"
)

// A 997 Hz sine in both channels measures as many LUFS as its peak is dBFS (EBU
// Tech 3341), so the right answer for a file is the level it was made at.
func sineAt(db float64) string {
	a := math.Pow(10, db/20)
	return fmt.Sprintf(`aevalsrc=%.6f*sin(2*PI*997*t)|%.6f*sin(2*PI*997*t):s=48000:d=5`, a, a)
}

type loudCase struct {
	name string
	args []string
	want float64 // LUFS, and dBTP but for a mono file
	mono bool    // one channel is half the power: 3 LU quieter at the same peak
	tol  float64
}

// The levels cover what a real collection held (-17.2 to -4.9 LUFS) and beyond.
var loudCases = []loudCase{
	{name: "loud.flac", args: []string{"-c:a", "flac"}, want: -4.9, tol: 0.2},
	{name: "quiet.flac", args: []string{"-c:a", "flac"}, want: -17.2, tol: 0.2},
	{name: "faint.wav", args: []string{"-c:a", "pcm_s16le"}, want: -45, tol: 0.2},
	{name: "mono.wav", args: []string{"-c:a", "pcm_s16le", "-ac", "1"}, want: -10, mono: true, tol: 0.2},
	{name: "loud.m4a", args: []string{"-c:a", "aac", "-b:a", "192k"}, want: -4.9, tol: 0.5},
	{name: "quiet.m4a", args: []string{"-c:a", "aac", "-b:a", "192k"}, want: -17.2, tol: 0.5},
	{name: "alac.m4a", args: []string{"-c:a", "alac"}, want: -11, tol: 0.2},
	{name: "loud.mp3", args: []string{"-c:a", "libmp3lame", "-b:a", "192k"}, want: -4.9, tol: 0.5},
	{name: "quiet.mp3", args: []string{"-c:a", "libmp3lame", "-b:a", "192k"}, want: -17.2, tol: 0.5},
	{name: "quiet.opus", args: []string{"-c:a", "libopus", "-b:a", "128k"}, want: -17.2, tol: 0.5},
	{name: "quiet.ogg", args: []string{"-c:a", "libvorbis", "-q:a", "6"}, want: -17.2, tol: 0.5},
}

func TestLoudnessLevels(t *testing.T) {
	requireFFmpeg(t)
	if !loudness.Available(contextBG()) {
		t.Fatal("this ffmpeg has no ebur128 filter: no file's loudness can be measured")
	}
	dir := t.TempDir()
	cover := makeCover(dir)
	for _, c := range loudCases {
		t.Run(c.name, func(t *testing.T) {
			p := filepath.Join(dir, c.name)
			args := append([]string{"-v", "error", "-y", "-f", "lavfi", "-i", sineAt(c.want)}, c.args...)
			if o, err := ffmpeg(append(args, p)...); err != nil {
				t.Skipf("not made here: %s", o)
			}
			checkLoudness(t, p, c)
		})
	}
	// Embedded artwork is a video stream, which must not be decoded or complained about.
	t.Run("cover", func(t *testing.T) {
		p := filepath.Join(dir, "cover.mp3")
		if o, err := ffmpeg("-v", "error", "-y", "-f", "lavfi", "-i", sineAt(-12), "-i", cover, "-map", "0:a", "-map", "1:v",
			"-c:a", "libmp3lame", "-b:a", "192k", "-c:v", "mjpeg", "-disposition:v", "attached_pic", p); err != nil {
			t.Skipf("not made here: %s", o)
		}
		checkLoudness(t, p, loudCase{name: "cover.mp3", want: -12, tol: 0.5})
	})
}

func checkLoudness(t *testing.T, path string, c loudCase) {
	t.Helper()
	r, err := loudness.Measure(contextBG(), path)
	if err != nil || r.Silent {
		t.Fatalf("got %+v, %v", r, err)
	}
	record("loudness "+c.name, map[string]any{"kind": "loudness", "source": c.name, "lufs": r.Integrated, "peak": r.TruePeak})
	want := c.want
	if c.mono {
		want -= 3
	}
	if math.Abs(r.Integrated-want) > c.tol {
		t.Errorf("loudness %.1f LUFS, want %.1f", r.Integrated, want)
	}
	if math.Abs(r.TruePeak-c.want) > c.tol {
		t.Errorf("true peak %.1f dBTP, want %.1f", r.TruePeak, c.want)
	}
}

// Between samples a wave can go higher than any of them. A quarter-rate sine
// sampled 45 degrees off its peaks reads 3 dB low to a sample-peak meter, and a
// boost worked out from that would clip.
func TestLoudnessPeakIsTruePeak(t *testing.T) {
	requireFFmpeg(t)
	p := filepath.Join(t.TempDir(), "between.wav")
	if o, err := ffmpeg("-v", "error", "-y", "-f", "lavfi", "-i", `aevalsrc=0.5*sin(2*PI*12000*t+PI/4):s=48000:d=3`, p); err != nil {
		t.Fatal(o)
	}
	r, err := loudness.Measure(contextBG(), p)
	if err != nil {
		t.Fatal(err)
	}
	record("loudness true peak", map[string]any{"kind": "loudness", "peak": r.TruePeak})
	// 0.5 is -6.0 dBFS; its samples only reach -9.0.
	if math.Abs(r.TruePeak+6) > 0.6 {
		t.Errorf("true peak %.1f dBTP, want about -6.0", r.TruePeak)
	}
}

// What has no loudness is told apart from what could not be measured this time.
func TestLoudnessSilentAndUnreadable(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := func(n string) string { return filepath.Join(dir, n) }
	run := func(args ...string) {
		t.Helper()
		if o, err := ffmpeg(append([]string{"-v", "error", "-y"}, args...)...); err != nil {
			t.Fatal(o)
		}
	}
	run("-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo", "-t", "5", path("silent.flac"))
	run("-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo", "-t", "5", "-c:a", "aac", path("silent.m4a"))
	run("-f", "lavfi", "-i", "sine=duration=0.2", path("short.wav"))
	run("-f", "lavfi", "-i", "color=size=64x64:duration=1", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-f", "mp4", path("no-audio.m4a"))
	run("-f", "lavfi", "-i", "sine=duration=5", "-c:a", "aac", path("whole.m4a"))
	whole, err := os.ReadFile(path("whole.m4a"))
	if err != nil {
		t.Fatal(err)
	}
	writeTemp(dir, "cut-short.m4a", whole[:len(whole)/2]) // its index was at the end
	writeTemp(dir, "junk.mp3", []byte("this is a text file with the wrong name"))
	writeTemp(dir, "empty.mp3", nil)

	for _, n := range []string{"silent.flac", "silent.m4a", "short.wav"} {
		r, err := loudness.Measure(contextBG(), path(n))
		record("loudness "+n, map[string]any{"kind": "loudness", "source": n, "silent": r.Silent})
		if err != nil || !r.Silent {
			t.Errorf("%s: got %+v, %v; want silent", n, r, err)
		}
	}
	for _, n := range []string{"no-audio.m4a", "cut-short.m4a", "junk.mp3", "empty.mp3"} {
		_, err := loudness.Measure(contextBG(), path(n))
		record("loudness "+n, map[string]any{"kind": "loudness", "source": n, "unreadable": errors.Is(err, loudness.ErrUnreadable)})
		if !errors.Is(err, loudness.ErrUnreadable) {
			t.Errorf("%s: err = %v, want ErrUnreadable", n, err)
		}
	}
	ctx, cancel := context.WithCancel(contextBG())
	cancel()
	if _, err := loudness.Measure(ctx, path("whole.m4a")); !errors.Is(err, context.Canceled) || errors.Is(err, loudness.ErrUnreadable) {
		t.Errorf("cancelled: err = %v", err)
	}
}

// The whole path a client sees: a scan through the API, the job it starts, and
// the numbers on the file, which nothing measures twice.
func TestLoudnessAfterScan(t *testing.T) {
	requireFFmpeg(t)
	api := newAPI(t, config.Library{Type: config.MediaTypeAudio}, func(dir string) {
		for n, src := range map[string]string{"loud.flac": sineAt(-5), "quiet.flac": sineAt(-17), "silent.flac": "anullsrc=r=44100:cl=stereo:d=3"} {
			if o, err := ffmpeg("-v", "error", "-y", "-f", "lavfi", "-i", src, filepath.Join(dir, n)); err != nil {
				t.Fatal(o)
			}
		}
		writeTemp(dir, "junk.mp3", []byte("this is a text file with the wrong name"))
	})
	if code, body := api.send("POST", "/api/libraries/media/scan", nil); code != 202 {
		t.Fatalf("scan: %d %s", code, body)
	}
	type rec struct {
		Status string   `json:"status"`
		LUFS   *float64 `json:"integrated_lufs"`
		Peak   *float64 `json:"true_peak_dbtp"`
	}
	got := map[string]rec{}
	for i := 0; len(got) < 4 && i < 300; i++ {
		sleepMS(100)
		var resp struct {
			Results []struct {
				Path     string `json:"path"`
				Loudness *rec   `json:"loudness"`
			} `json:"results"`
		}
		_, _, body := api.get("/api/search?library=media")
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatal(err)
		}
		for _, r := range resp.Results {
			if r.Loudness != nil {
				got[r.Path] = *r.Loudness
			}
		}
	}
	for n, want := range map[string]float64{"loud.flac": -5, "quiet.flac": -17} {
		if r := got[n]; r.Status != "measured" || r.LUFS == nil || r.Peak == nil || math.Abs(*r.LUFS-want) > 0.2 || math.Abs(*r.Peak-want) > 0.2 {
			t.Errorf("%s: %+v, want %.0f", n, r, want)
		}
	}
	for n, want := range map[string]string{"silent.flac": "silent", "junk.mp3": "unreadable"} {
		if r := got[n]; r.Status != want || r.LUFS != nil || r.Peak != nil {
			t.Errorf("%s: %+v, want only %s", n, r, want)
		}
	}
	if n, err := api.store.CountLoudnessPending(contextBG(), "media"); err != nil || n != 0 {
		t.Errorf("%d files left to measure, err %v", n, err)
	}
}
