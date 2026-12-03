package ffmpegcompat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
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

// toolTimeout bounds every ffmpeg the suite runs to make or read a fixture.
// Any one of them takes well under a second on a healthy build; without a bound
// a rare ffmpeg hang stalls the whole test binary until go test's own limit
// (20 minutes in the image build) and says nothing about which command it was.
var toolTimeout = 2 * time.Minute

// runTool runs name with args under toolTimeout and returns its output (stdout
// and stderr together when combined, stdout alone otherwise). When the bound is
// reached the process is killed and the error names the full command line and
// whatever the tool had printed, so a hang shows the shape that hangs.
func runTool(combined bool, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 2 * time.Second
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	if combined {
		cmd.Stderr = &out
	} else {
		cmd.Stderr = &errBuf
	}
	err := cmd.Run()
	if ctx.Err() != nil {
		return out.Bytes(), fmt.Errorf("%s did not finish within %v and was killed: %s %s\noutput so far: %s%s",
			name, toolTimeout, name, strings.Join(args, " "), out.String(), errBuf.String())
	}
	return out.Bytes(), err
}

// ffmpeg runs ffmpeg and returns its combined output.
func ffmpeg(args ...string) (string, error) {
	out, err := runTool(true, "ffmpeg", append([]string{"-nostdin", "-hide_banner"}, args...)...)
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
	out, err := runTool(false, "ffmpeg", append([]string{"-nostdin"}, args...)...)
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
// warning level, except the one informational line below. A clean synthetic
// file says nothing.
func decodeWarnings(path string) (string, error) {
	out, err := runTool(true, "ffmpeg", "-nostdin", "-v", "warning", "-i", path, "-an", "-f", "null", "-")
	return withoutBenign(string(out)), err
}

// benignWarning matches the line ffmpeg 9 prints for any QuickTime file whose
// video stream carries a vendor_id tag, such as every .mov ffmpeg itself writes
// (tag FFMP): "Discarding stream metadata 'vendor_id' because the stream is
// being re-encoded." The decode that prints it exits 0 and decodes every frame,
// and nothing in the server reads this line. ffmpeg 8.1 did not print it.
// Only this exact line is ignored, so any other warning still fails a check.
var benignWarning = regexp.MustCompile(`^\[vost#\d+:\d+/wrapped_avframe @ 0x[0-9a-f]+\] Discarding stream metadata 'vendor_id' because the stream is being re-encoded\. Use '-keep_metadata vendor_id' to keep it\.$`)

func withoutBenign(output string) string {
	var kept []string
	for _, line := range strings.Split(output, "\n") {
		if !benignWarning.MatchString(strings.TrimSpace(line)) {
			kept = append(kept, line)
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func TestWithoutBenign(t *testing.T) {
	benign := "[vost#0:0/wrapped_avframe @ 0x7a3cca8300] Discarding stream metadata 'vendor_id' because the stream is being re-encoded. Use '-keep_metadata vendor_id' to keep it."
	real := "[h264 @ 0x1234] error while decoding MB 3 4, bytestream -5"
	for name, c := range map[string]struct{ in, want string }{
		"only the benign line":          {benign + "\n", ""},
		"a real warning is kept":        {real + "\n", real},
		"a real warning beside it":      {benign + "\n" + real + "\n", real},
		"another discarded tag is kept": {strings.Replace(benign, "vendor_id", "encoder", 2), strings.Replace(benign, "vendor_id", "encoder", 2)},
	} {
		if got := withoutBenign(c.in); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

var psnrLine = regexp.MustCompile(`psnr_avg:(\S+)`)

// rawFrames decodes path's video (from..from+dur seconds of it, when dur > 0) to
// raw 8-bit 4:2:0 frames, in presentation order, one slice per frame.
func rawFrames(path string, from, dur float64, onTimeline bool) ([][]byte, error) {
	w, h, err := frameSize(path)
	if err != nil {
		return nil, err
	}
	args := []string{"-nostdin", "-v", "error"}
	if from > 0 {
		args = append(args, "-ss", strconv.FormatFloat(from, 'f', 6, 64))
	}
	if dur > 0 {
		args = append(args, "-t", strconv.FormatFloat(dur, 'f', 6, 64))
	}
	mode := []string{"-fps_mode", "passthrough"}
	if onTimeline { // sample at the clip's rate by presentation time, as a player shows it
		mode = []string{"-fps_mode", "cfr", "-r", strconv.Itoa(fps)}
	}
	args = append(args, "-i", path, "-an", "-sn", "-map", "0:v:0")
	args = append(args, mode...)
	args = append(args,
		"-pix_fmt", "yuv420p", "-s", fmt.Sprintf("%dx%d", w, h), "-f", "rawvideo", "-")
	out, err := runTool(false, "ffmpeg", args...)
	if err != nil {
		return nil, fmt.Errorf("decoding %s: %w", filepath.Base(path), err)
	}
	size := w * h * 3 / 2
	var frames [][]byte
	for len(out) >= size {
		frames = append(frames, out[:size])
		out = out[size:]
	}
	return frames, nil
}

func frameSize(path string) (w, h int, err error) {
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height:stream_side_data=rotation",
		"-of", "json", path).Output()
	if err != nil {
		return 0, 0, err
	}
	var j struct {
		Streams []struct {
			Width, Height int
			SideData      []struct{ Rotation float64 } `json:"side_data_list"`
		}
	}
	if err := json.Unmarshal(out, &j); err != nil || len(j.Streams) == 0 {
		return 0, 0, fmt.Errorf("no video stream in %s: %v", path, err)
	}
	st := j.Streams[0]
	w, h = st.Width, st.Height
	// A decode applies the display rotation, so the frames it returns are the
	// rotated size, not the coded one.
	for _, sd := range st.SideData {
		if r := int(math.Abs(sd.Rotation)) % 180; r == 90 {
			w, h = h, w
		}
	}
	return w, h, nil
}

// psnrStats compares got's frames, in order, with want's frames from start for
// dur seconds, pairing them by position, and returns the lowest and the mean
// PSNR (dB; identical frames count as 60) and the number of frames compared.
// Both are decoded, so this sees what a player would show: a cut that is a
// frame early or late, or has a wrong edge, scores low even when every count
// looks right. It is done here, not with ffmpeg's psnr filter, which pairs
// frames by timestamp and misreads B-frame streams across timebases.
func psnrStats(got, want string, start, dur float64, dir string) (min, mean float64, n int, err error) {
	return psnrCompare(got, want, start, dur, false)
}

// psnrOnTimeline is psnrStats with both sides sampled by presentation time
// instead of paired by position: for an encode that keeps the source's
// timeline (-fps_mode cfr) and so may repeat a frame where the source has a gap.
func psnrOnTimeline(got, want string, start, dur float64) (min, mean float64, n int, err error) {
	return psnrCompare(got, want, start, dur, true)
}

func psnrCompare(got, want string, start, dur float64, onTimeline bool) (min, mean float64, n int, err error) {
	a, err := rawFrames(got, 0, dur, onTimeline)
	if err != nil {
		return 0, 0, 0, err
	}
	b, err := rawFrames(want, start, dur, onTimeline)
	if err != nil {
		return 0, 0, 0, err
	}
	n = len(a)
	if len(b) < n {
		n = len(b)
	}
	if n == 0 {
		return 0, 0, 0, fmt.Errorf("no frames to compare")
	}
	min = math.Inf(1)
	sum := 0.0
	for i := 0; i < n; i++ {
		p := framePSNR(a[i], b[i])
		sum += p
		if p < min {
			min = p
		}
	}
	return min, sum / float64(n), n, nil
}

// framePSNR is the PSNR in dB between two raw frames of the same size, capped
// at 60 for identical ones.
func framePSNR(a, b []byte) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var se float64
	for j := range a {
		d := float64(a[j]) - float64(b[j])
		se += d * d
	}
	if se == 0 {
		return 60
	}
	return math.Min(60, 10*math.Log10(255*255/(se/float64(len(a)))))
}

// minPSNR is psnrStats' worst frame.
func minPSNR(got, want string, start, dur float64, dir string) (float64, int, error) {
	min, _, n, err := psnrStats(got, want, start, dur, dir)
	return min, n, err
}

// contextBG keeps call sites short.
func contextBG() context.Context { return context.Background() }

// clip describes a synthetic source of any container and codec mix, for the
// Encode and HLS tests. Nothing here is a real file: the picture is testsrc2
// and the sound a tone (two tones for a second audio track).
type clip struct {
	name    string
	ext     string
	vargs   []string // video encoder and settings
	aargs   []string // audio encoder, applied to every audio track
	audios  int      // audio tracks, default 1
	noAudio bool
	subs    bool   // one SRT subtitle track (Matroska only)
	secs    int    // default clipSecs
	fmt     string // forced output format, "" for the extension's
	// gap names a known problem with this clip. The test then expects to see
	// one, and fails when it no longer does, so a fix is noticed.
	gap string
}

func (c clip) seconds() int {
	if c.secs > 0 {
		return c.secs
	}
	return clipSecs
}

// synth writes the clip into dir and returns its path. A clip this ffmpeg
// cannot make (an encoder it lacks) returns an error, which callers skip on:
// it is the build's gap, recorded by TestToolchain, not the case's.
func (c clip) synth(dir string) (string, error) {
	path := filepath.Join(dir, c.name+c.ext)
	d := strconv.Itoa(c.seconds())
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=" + clipSize + ":rate=" + strconv.Itoa(fps) + ":duration=" + d}
	audios := c.audios
	if audios == 0 && !c.noAudio {
		audios = 1
	}
	for i := 0; i < audios; i++ {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency="+strconv.Itoa(440+110*i)+":duration="+d)
	}
	next := 1 + audios
	if c.subs {
		srt := filepath.Join(dir, c.name+".srt")
		if err := os.WriteFile(srt, []byte("1\n00:00:01,000 --> 00:00:03,000\nfirst line\n\n2\n00:00:05,000 --> 00:00:07,000\nsecond line\n"), 0o644); err != nil {
			return "", err
		}
		args = append(args, "-i", srt)
	}
	args = append(args, "-map", "0:v")
	for i := 0; i < audios; i++ {
		args = append(args, "-map", strconv.Itoa(1+i)+":a")
	}
	if c.subs {
		args = append(args, "-map", strconv.Itoa(next)+":s", "-c:s", "srt")
	}
	args = append(args, c.vargs...)
	args = append(args, c.aargs...)
	if c.fmt != "" {
		args = append(args, "-f", c.fmt)
	}
	args = append(args, "-t", d, path)
	if out, err := ffmpeg(args...); err != nil {
		return "", fmt.Errorf("%v: %s", err, out)
	}
	return path, nil
}

// streamCounts reports how many streams of each type path holds.
func streamCounts(path string) (map[string]int, error) {
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_type", "-of", "csv=p=0", path).Output()
	if err != nil {
		return nil, err
	}
	n := map[string]int{}
	for _, f := range strings.Fields(string(out)) {
		n[strings.Trim(f, ",")]++
	}
	return n, nil
}

// probeField returns one ffprobe field of the first stream of a type
// ("v:0"), or "" if there is none.
func probeField(path, sel, field string) string {
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", sel, "-show_entries", "stream="+field,
		"-of", "default=nw=1:nk=1", path).Output()
	if err != nil {
		return ""
	}
	if f := strings.Fields(string(out)); len(f) > 0 {
		return f[0]
	}
	return ""
}

// duration is the container's duration in seconds.
func duration(path string) float64 {
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", path).Output()
	if err != nil {
		return 0
	}
	f, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return f
}

// firstPTS is the presentation time of a segment's first video packet: where a
// player puts it on the timeline.
func firstPTS(t *testing.T, path string) float64 {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-of", "csv=p=0",
		"-show_entries", "packet=pts_time", "-read_intervals", "%+#1", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	f, err := strconv.ParseFloat(strings.Trim(strings.TrimSpace(string(out)), ","), 64)
	if err != nil {
		t.Fatalf("pts of %s from %q: %v", path, out, err)
	}
	return f
}
