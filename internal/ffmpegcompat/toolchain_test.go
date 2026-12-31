package ffmpegcompat

import (
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/photoconvert"
	shipped "github.com/tidecomb/tidecomb-server/packaging/ffmpeg"
)

// TestToolchain records what this ffmpeg is, so a comparison can say "x265
// went from 4.2 to 4.1 and lost its thread pool" before anyone reads a cut.
//
// It fails only on what the server cannot do without: the two encoders smart
// cut and Encode use, and the filter the quality check runs. An ffmpeg that is
// not the one we ship is only a warning, since a contributor may use their
// system's, unless COMPAT_SHIPPED is set, as the image and DMG checks do.
func TestToolchain(t *testing.T) {
	requireFFmpeg(t)
	info := map[string]any{"kind": "toolchain"}

	out, _ := ffmpeg("-version")
	info["ffmpeg"] = strings.SplitN(out, "\n", 2)[0]
	info["ffmpeg_is_gpl"] = strings.Contains(out, "--enable-gpl")

	differences, err := shipped.Differences(out, runtime.GOOS)
	if err != nil {
		t.Fatal(err)
	}
	info["ffmpeg_is_ours"] = len(differences) == 0
	if len(differences) > 0 {
		path, _ := exec.LookPath("ffmpeg")
		say := t.Logf
		if os.Getenv("COMPAT_SHIPPED") != "" {
			say = t.Errorf
		}
		say("WARNING: %s is not the ffmpeg we ship: %s. Tests here do not show what the server does; on Linux, task ffmpeg:install installs ours.",
			path, strings.Join(differences, "; "))
	}

	for _, name := range []string{"libx264", "libx265"} {
		info["encoder_"+name] = hasEncoder(name)
		if !hasEncoder(name) {
			t.Errorf("ffmpeg has no %s encoder", name)
		}
	}
	filters, _ := ffmpeg("-filters")
	info["filter_libvmaf"] = strings.Contains(filters, " libvmaf ")
	if !strings.Contains(filters, " libvmaf ") {
		t.Errorf("ffmpeg has no libvmaf filter: the encode quality check cannot run")
	}
	info["filter_ebur128"] = strings.Contains(filters, " ebur128 ")
	if !strings.Contains(filters, " ebur128 ") {
		t.Errorf("ffmpeg has no ebur128 filter: loudness cannot be measured")
	}
	decoders, _ := ffmpeg("-decoders")
	info["decoder_libdav1d"] = strings.Contains(decoders, " libdav1d ")
	info["bsf_trace_headers"] = func() bool { o, _ := ffmpeg("-bsfs"); return strings.Contains(o, "trace_headers") }()

	// x265 announces its version and whether it made a thread pool. Without a
	// pool it also turns WPP off, which is what broke smart cut in 0.1.6; the
	// server works around it (internal/x265), so this is recorded, not failed.
	enc, _ := ffmpeg("-f", "lavfi", "-i", "color=size=256x256:rate=25", "-frames:v", "1",
		"-pix_fmt", "yuv420p", "-c:v", "libx265", "-f", "null", "-")
	if m := regexp.MustCompile(`HEVC encoder version (\S+)`).FindStringSubmatch(enc); m != nil {
		info["x265_version"] = m[1]
	}
	switch {
	case strings.Contains(enc, "No thread pool allocated"):
		info["x265_thread_pool"] = "none"
		t.Log("libx265 made no thread pool here (WPP off, encodes slow): smart cut and Encode name a pool size to work around it")
	case strings.Contains(enc, "Thread pool created"):
		info["x265_thread_pool"] = "created"
	default:
		info["x265_thread_pool"] = "unknown"
	}
	x264, _ := ffmpeg("-f", "lavfi", "-i", "color=size=256x256:rate=25", "-frames:v", "1",
		"-pix_fmt", "yuv420p", "-c:v", "libx264", "-f", "null", "-")
	if m := regexp.MustCompile(`using cpu capabilities`).FindString(x264); m != "" {
		info["x264_runs"] = true
	}
	if _, err := exec.LookPath("kid3-cli"); err == nil {
		info["kid3_cli"] = true
	}
	// The photo tools, which differ by platform: sips on a Mac, vips in the image.
	for _, tool := range []string{"exiftool", "vips", "sips", "heif-enc", "heif-convert", "heif-thumbnailer", "dcraw_emu", "czkawka_cli"} {
		_, err := exec.LookPath(tool)
		info["tool_"+tool] = err == nil
	}
	info["photo_backend"] = photoconvert.BackendName()
	info["photo_writes_heic"] = photoconvert.Supports(photoconvert.HEIC)
	info["photo_writes_jpeg"] = photoconvert.Supports(photoconvert.JPEG)
	record("0 toolchain", info)
	t.Logf("%v", info)
}
