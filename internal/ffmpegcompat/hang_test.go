package ffmpegcompat

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/hls"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/smartcut"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// TestHangs runs what the server runs, many times, and fails if any run hangs.
//
// Why: ffmpeg 8.1.x deadlocks, with every thread asleep and no CPU, in a command
// that has -shortest, a video stream and a subtitle stream (see the canary
// below), in about one run in a hundred to two hundred. Nothing the server runs
// has that shape, but a different ffmpeg could widen it, and a hang in the
// server is a job stuck forever. A normal run takes well under a second, so a
// run still going after hangTimeout is a hang.
//
// COMPAT_HANG_RUNS is the number of runs per command: 15 by default, enough to
// catch a command that hangs often; 0 skips the test; a soak is thousands
// (task compat:soak). The canary is recorded, not judged: at 30 runs it is
// usually clean, and over thousands its rate is the measure of whether a new
// build is better or worse than the last. Compare "observed_hung" between
// builds, with the same number of runs and the same CPU count.
const hangTimeout = 30 * time.Second

func hangRuns(t *testing.T) int {
	if s := os.Getenv("COMPAT_HANG_RUNS"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			t.Fatalf("COMPAT_HANG_RUNS=%q: want a non-negative number", s)
		}
		return n
	}
	return 15
}

// hangCase is one command. run returns nil, errHung (it was still going at the
// deadline) or another error (it failed, which is a different problem).
type hangCase struct {
	name   string
	canary bool
	setup  func(t *testing.T, dir string) (run func(ctx context.Context, i int) error)
}

var errHung = errors.New("hung")

// shell runs ffmpeg with args and maps a deadline to errHung.
func shell(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "ffmpeg", append([]string{"-nostdin", "-v", "error", "-y"}, args...)...)
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return errHung
	}
	if err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	return nil
}

// guarded runs f and maps both its own deadline error and a run that ignores
// its context to errHung.
func guarded(ctx context.Context, f func(context.Context) error) error {
	done := make(chan error, 1)
	go func() { done <- f(ctx) }()
	select {
	case err := <-done:
		if ctx.Err() != nil {
			return errHung
		}
		return err
	case <-time.After(hangTimeout + 5*time.Second):
		return errHung
	}
}

func hangCases() []hangCase {
	h265 := encodeprofile.Profile{Name: "h265", Codec: encodeprofile.CodecH265, CRF: 28, AudioBitrate: encodeprofile.AudioBitrate128}
	h264p := encodeprofile.Profile{Name: "h264", Codec: encodeprofile.CodecH264, CRF: 23, AudioBitrate: encodeprofile.AudioBitrate128}
	hevc := []string{"-c:v", "libx265", "-preset", "veryfast", "-crf", "22", "-pix_fmt", "yuv420p", "-tag:v", "hvc1", "-x265-params", "pools=4"}

	encode := func(c clip, p encodeprofile.Profile) func(*testing.T, string) func(context.Context, int) error {
		return func(t *testing.T, dir string) func(context.Context, int) error {
			return func(ctx context.Context, i int) error {
				return guarded(ctx, func(ctx context.Context) error {
					store := mtest.Store(t)
					lib := config.Library{ID: "videos", Name: "videos", Path: filepath.Join(dir, fmt.Sprintf("enc%d", i)), Type: config.MediaTypeVideo}
					if err := os.MkdirAll(lib.Path, 0o755); err != nil {
						return err
					}
					defer os.RemoveAll(lib.Path)
					if err := store.CreateLibrary(ctx, &lib); err != nil {
						return err
					}
					if _, err := c.synth(lib.Path); err != nil {
						return err
					}
					if _, err := scan.Scan(ctx, store, lib); err != nil {
						return err
					}
					files, err := store.SearchFiles(ctx, "", nil, "", 0, 0)
					if err != nil || len(files) != 1 {
						return fmt.Errorf("index: %v, %d files", err, len(files))
					}
					out, err := scan.ApplyProfileFile(ctx, store, lib, files[0].ID, p, false, "", scan.ApplyProfileOptions{})
					if err != nil {
						return err
					}
					if out.Status != "applied" {
						return fmt.Errorf("status %q: %s", out.Status, out.Reason)
					}
					return nil
				})
			}
		}
	}

	hlsSegment := func(c clip) func(*testing.T, string) func(context.Context, int) error {
		return func(t *testing.T, dir string) func(context.Context, int) error {
			src, err := c.synth(dir)
			if err != nil {
				t.Skipf("could not make %s: %v", c.name, err)
			}
			plan := hls.PlanFor(probeField(src, "v:0", "codec_name"), probeField(src, "a:0", "codec_name"))
			return func(ctx context.Context, i int) error {
				return guarded(ctx, func(ctx context.Context) error {
					s, err := hls.New(ctx, hls.Options{Src: src, Dir: filepath.Join(dir, fmt.Sprintf("hls%d", i)), Duration: duration(src), Plan: plan})
					if err != nil {
						return err
					}
					defer s.Close()
					_, err = s.Segment(ctx, 1)
					return err
				})
			}
		}
	}

	cut := func(c clip) func(*testing.T, string) func(context.Context, int) error {
		return func(t *testing.T, dir string) func(context.Context, int) error {
			src, err := c.synth(dir)
			if err != nil {
				t.Skipf("could not make %s: %v", c.name, err)
			}
			return func(ctx context.Context, i int) error {
				return guarded(ctx, func(ctx context.Context) error {
					dst := filepath.Join(dir, fmt.Sprintf("cut%d.mp4", i))
					defer os.Remove(dst)
					_, err := smartcut.Write(ctx, src, dst, videocut.Range{Start: 2.0, End: 8.0}, profile, nil, smartcut.WriteOptions{})
					return err
				})
			}
		}
	}

	// Two clips for the commands that read a file.
	plain := clip{name: "plain", ext: ".mp4", vargs: append([]string{"-g", "50"}, h264...), aargs: aac, secs: 8}
	subs := clip{name: "subs", ext: ".mkv", vargs: h264, aargs: aac, audios: 2, subs: true, secs: 2}

	return []hangCase{
		{name: "encode-h265", setup: encode(clip{name: "e", ext: ".mp4", vargs: h264, aargs: aac, secs: 2}, h265)},
		{name: "encode-h264", setup: encode(clip{name: "e", ext: ".mp4", vargs: h264, aargs: aac, secs: 2}, h264p)},
		// The nearest shape to the canary the server runs: video, several audio
		// tracks and a subtitle track, with no -shortest.
		{name: "encode-mkv-audio-subs", setup: encode(subs, h265)},
		{name: "hls-copy", setup: hlsSegment(clip{name: "c", ext: ".mkv", vargs: append([]string{"-g", "50"}, h264...), aargs: aac, secs: 12})},
		{name: "hls-encode", setup: hlsSegment(clip{name: "r", ext: ".mp4", aargs: aac, secs: 12, vargs: append([]string{"-g", "50"}, hevc...)})},
		{name: "smartcut-h264", setup: cut(clip{name: "s", ext: ".mp4", vargs: append([]string{"-force_key_frames", keyframes}, h264...), aargs: aac})},
		{name: "smartcut-hevc", setup: cut(clip{name: "s", ext: ".mp4", aargs: aac, vargs: append([]string{"-force_key_frames", keyframes}, hevc...)})},
		{name: "thumbnail", setup: func(t *testing.T, dir string) func(context.Context, int) error {
			src, err := plain.synth(dir)
			if err != nil {
				t.Skip(err)
			}
			return func(ctx context.Context, i int) error {
				return shell(ctx, "-ss", "3", "-i", src, "-frames:v", "1", "-vf", "scale=160:-2", filepath.Join(dir, fmt.Sprintf("t%d.jpg", i)))
			}
		}},
		// libvmaf with shortest=1, the quality check's pass, which shares the word
		// but not the option; and with -ss/-t as the check uses it.
		{name: "libvmaf-shortest", setup: vmaf(plain, false)},
		{name: "libvmaf-ss-t", setup: vmaf(plain, true)},
		// The canary: the trigger, as found. Three audio tracks, a subtitle track,
		// libx265 and -shortest, into Matroska.
		{name: "canary-shortest-subtitle", canary: true, setup: func(t *testing.T, dir string) func(context.Context, int) error {
			srt := filepath.Join(dir, "subs.srt")
			os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:00,900\nline\n"), 0o644)
			return func(ctx context.Context, i int) error {
				return shell(ctx,
					"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=1",
					"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1",
					"-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000:duration=1",
					"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=1",
					"-i", srt, "-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:a", "-map", "4:s",
					"-c:v", "libx265", "-x265-params", "log-level=error", "-pix_fmt", "yuv420p",
					"-c:a:0", "ac3", "-c:a:1", "aac", "-c:a:2", "pcm_u8", "-c:s", "srt", "-shortest",
					filepath.Join(dir, fmt.Sprintf("canary%d.mkv", i)))
			}
		}},
	}
}

func vmaf(c clip, seek bool) func(*testing.T, string) func(context.Context, int) error {
	return func(t *testing.T, dir string) func(context.Context, int) error {
		src, err := c.synth(dir)
		if err != nil {
			t.Skip(err)
		}
		if out, _ := ffmpeg("-filters"); !strings.Contains(out, " libvmaf ") {
			t.Skip("this ffmpeg has no libvmaf")
		}
		enc := filepath.Join(dir, "enc.mp4")
		if out, err := ffmpeg("-v", "error", "-y", "-i", src, "-an", "-c:v", "libx264", "-crf", "30", enc); err != nil {
			t.Skipf("encode for vmaf: %v %s", err, out)
		}
		return func(ctx context.Context, i int) error {
			// Each input takes its own seek, as the quality check gives them.
			args := []string{"-i", enc, "-i", src}
			if seek {
				args = []string{"-ss", "1", "-t", "4", "-i", enc, "-ss", "1", "-t", "4", "-i", src}
			}
			args = append(args, "-lavfi",
				"[0:v]setpts=PTS-STARTPTS[a];[1:v]setpts=PTS-STARTPTS[b];[a][b]libvmaf=shortest=1", "-f", "null", "-")
			return shell(ctx, args...)
		}
	}
}

// TestHangDetectorSeesAHang is the control (-re holds the run to real time, so it
// is still going at the deadline): a run that does not finish must
// come back as errHung, and a run that does must not.
func TestHangDetectorSeesAHang(t *testing.T) {
	requireFFmpeg(t)
	long := []string{"-re", "-f", "lavfi", "-i", "testsrc=size=64x64:rate=25:duration=600", "-f", "null", "-"}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := time.Now()
	if err := shell(ctx, long...); !errors.Is(err, errHung) {
		t.Errorf("a run cut off at its deadline gave %v, want errHung", err)
	}
	if time.Since(started) > 10*time.Second {
		t.Errorf("the hung run took %s to be given up on", time.Since(started))
	}
	short := []string{"-f", "lavfi", "-i", "testsrc=size=64x64:rate=25:duration=1", "-f", "null", "-"}
	if err := shell(context.Background(), short...); err != nil {
		t.Errorf("a run that finishes gave %v", err)
	}
}

func TestHangs(t *testing.T) {
	requireFFmpeg(t)
	runs := hangRuns(t)
	if runs == 0 {
		t.Skip("COMPAT_HANG_RUNS=0")
	}
	workers := runtime.NumCPU()
	if workers > 8 {
		workers = 8
	}
	for _, hc := range hangCases() {
		hc := hc
		t.Run(hc.name, func(t *testing.T) {
			dir := t.TempDir()
			run := hc.setup(t, dir)
			var hung, failed atomic.Int32
			var firstErr atomic.Value
			var next atomic.Int32
			var wg sync.WaitGroup
			started := time.Now()
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						i := int(next.Add(1)) - 1
						if i >= runs {
							return
						}
						ctx, cancel := context.WithTimeout(context.Background(), hangTimeout)
						err := run(ctx, i)
						cancel()
						switch {
						case errors.Is(err, errHung):
							hung.Add(1)
						case err != nil:
							failed.Add(1)
							firstErr.CompareAndSwap(nil, err.Error())
						}
					}
				}()
			}
			wg.Wait()
			rec := map[string]any{"kind": "hang", "command": hc.name, "runs": runs}
			key := "hang " + hc.name
			t.Logf("%s: %d runs, %d hung, %d failed, %s on %d workers", hc.name, runs, hung.Load(), failed.Load(), time.Since(started).Round(time.Second), workers)
			if hc.canary {
				rec["observed_hung"] = int(hung.Load())
				record(key, rec)
				if failed.Load() > 0 {
					t.Skipf("the canary could not run here: %v", firstErr.Load())
				}
				return
			}
			rec["hung"] = hung.Load() > 0
			rec["failed"] = failed.Load() > 0
			record(key, rec)
			if hung.Load() > 0 {
				t.Errorf("%d of %d runs hung (a run still going after %s)", hung.Load(), runs, hangTimeout)
			}
			if failed.Load() > 0 {
				t.Errorf("%d of %d runs failed: %v", failed.Load(), runs, firstErr.Load())
			}
		})
	}
}
