package ffmpegcompat

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const (
	fps       = 25
	clipSecs  = 10
	clipSize  = "256x144"
	keyframes = "0,1.52,3.0,3.2,6.0,9.52" // irregular on purpose, as the other cut tests do
)

func requireFFmpeg(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
}

// ffmpeg runs ffmpeg and returns its combined output.
func ffmpeg(args ...string) (string, error) {
	out, err := exec.Command("ffmpeg", append([]string{"-nostdin", "-hide_banner"}, args...)...).CombinedOutput()
	return string(out), err
}

// hasEncoder reports whether this ffmpeg lists the encoder.
func hasEncoder(name string) bool {
	out, err := ffmpeg("-encoders")
	if err != nil {
		return false
	}
	re := regexp.MustCompile(`(?m)^\s*V\S*\s+` + regexp.QuoteMeta(name) + `\s`)
	return re.MatchString(out)
}

// frameHashes decodes path's video (from..to seconds of it, when to > from) and
// returns one md5 per frame: content, whatever timestamps a muxer wrote.
func frameHashes(path string, from, to float64) ([]string, error) {
	args := []string{"-v", "error", "-i", path}
	if to > from {
		args = append(args, "-ss", strconv.FormatFloat(from, 'f', -1, 64), "-to", strconv.FormatFloat(to, 'f', -1, 64))
	}
	args = append(args, "-an", "-c:v", "rawvideo", "-f", "framemd5", "-")
	out, err := exec.Command("ffmpeg", append([]string{"-nostdin"}, args...)...).Output()
	if err != nil {
		return nil, fmt.Errorf("decoding %s: %w", filepath.Base(path), err)
	}
	var hashes []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		hashes = append(hashes, f[len(f)-1])
	}
	return hashes, nil
}

// decodeWarnings decodes path's video and returns everything ffmpeg said at
// warning level. A clean synthetic file says nothing.
func decodeWarnings(path string) (string, error) {
	var buf bytes.Buffer
	cmd := exec.Command("ffmpeg", "-nostdin", "-v", "warning", "-i", path, "-an", "-f", "null", "-")
	cmd.Stderr = &buf
	cmd.Stdout = &buf
	err := cmd.Run()
	return strings.TrimSpace(buf.String()), err
}

var psnrLine = regexp.MustCompile(`psnr_avg:(\S+)`)

// minPSNR compares got's frames, in order, with want's frames from start for
// dur seconds, and returns the lowest per-frame PSNR (dB; +Inf for identical
// frames). Both are decoded, so this sees what a player would show. A cut
// that is a frame early or late, or has a wrong edge, shows up as a low
// minimum even when every count looks right.
func minPSNR(got, want string, start, dur float64, dir string) (float64, int, error) {
	stats := filepath.Join(dir, "psnr.txt")
	defer os.Remove(stats)
	_, err := ffmpeg("-v", "error", "-i", got,
		"-ss", strconv.FormatFloat(start, 'f', 6, 64), "-t", strconv.FormatFloat(dur, 'f', 6, 64), "-i", want,
		"-lavfi", "[0:v][1:v]psnr=stats_file="+stats, "-f", "null", "-")
	if err != nil {
		return 0, 0, fmt.Errorf("psnr: %w", err)
	}
	data, err := os.ReadFile(stats)
	if err != nil {
		return 0, 0, err
	}
	min, n := math.Inf(1), 0
	for _, line := range strings.Split(string(data), "\n") {
		m := psnrLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		v := math.Inf(1)
		if m[1] != "inf" {
			if v, err = strconv.ParseFloat(m[1], 64); err != nil {
				return 0, 0, err
			}
		}
		n++
		if v < min {
			min = v
		}
	}
	return min, n, nil
}

// contextBG keeps call sites short.
func contextBG() context.Context { return context.Background() }
