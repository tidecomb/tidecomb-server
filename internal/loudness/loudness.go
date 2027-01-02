package loudness

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/nice"
)

// Result is one file's measurement. The numbers mean nothing when Silent.
type Result struct {
	Silent     bool
	Integrated float64 // LUFS
	TruePeak   float64 // dBTP; above 0 is possible
}

// ErrUnreadable reports that ffmpeg ran and could not measure the file: it has
// no audio, or none that decodes. Trying again gives the same answer.
var ErrUnreadable = errors.New("no audio could be measured")

// silenceFloor is the filter's absolute gate, which it reports as the
// integrated loudness when nothing was above it.
const silenceFloor = -70.0

// maxToolMessage bounds how much of ffmpeg's stderr goes into an error.
const maxToolMessage = 300

// tailSize is how much of ffmpeg's stderr is kept. The summary comes last, and
// a damaged file can print a complaint for every frame before it.
const tailSize = 64 * 1024

var found atomic.Bool

// Available reports whether ffmpeg is on PATH and has the ebur128 filter.
// Without that check, an ffmpeg built without the filter would have every file
// recorded as unreadable. Only a yes is remembered: ffmpeg can be installed
// while the server runs.
func Available(ctx context.Context) bool {
	if found.Load() {
		return true
	}
	out, err := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-v", "error", "-filters").Output()
	if err != nil || !strings.Contains(string(out), " ebur128 ") {
		return false
	}
	found.Store(true)
	return true
}

// Measure decodes path's first decodable audio stream and measures it, at
// nice.BatchLevel: nobody is waiting for it.
func Measure(ctx context.Context, path string) (Result, error) {
	cmd := nice.CommandContextAt(ctx, nice.BatchLevel(), "ffmpeg",
		"-nostdin", "-hide_banner", "-nostats", "-v", "info",
		"-i", path, "-map", fmt.Sprintf("0:a:%d", mediainfo.AudioStream(ctx, path, nice.BatchLevel())), "-vn", "-sn", "-dn",
		"-af", "ebur128=peak=true:framelog=quiet", "-f", "null", "-")
	stderr := &tail{max: tailSize}
	cmd.Stderr = stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && aboutTheFile(exit.ExitCode()) {
			return Result{}, fmt.Errorf("%w: %s", ErrUnreadable, toolMessage(stderr.String(), err))
		}
		return Result{}, fmt.Errorf("running ffmpeg: %w", err)
	}
	r, ok := parse(stderr.String())
	if !ok {
		return Result{}, fmt.Errorf("%w: ffmpeg printed no loudness summary", ErrUnreadable)
	}
	return r, nil
}

// aboutTheFile reports whether an exit code is ffmpeg's verdict on its input,
// rather than a process that was killed (-1), was interrupted (255) or never
// became ffmpeg (126 and 127, from nice).
func aboutTheFile(code int) bool {
	return code > 0 && code != 126 && code != 127 && code != 255
}

// summary matches the block the filter prints at the end. It is anchored on the
// filter's own log prefix, because ffmpeg prints the file's tags above it.
var summary = regexp.MustCompile(`\[Parsed_ebur128_\d+ @ [^\]]*\] Summary:\s+` +
	`Integrated loudness:\s+I:\s+(\S+) LUFS[\s\S]*?` +
	`True peak:\s+Peak:\s+(\S+) dBFS`)

// parse reads the numbers out of ffmpeg's log.
func parse(log string) (Result, bool) {
	out := Result{Silent: true}
	ok := false
	for _, m := range summary.FindAllStringSubmatch(log, -1) {
		i, ierr := strconv.ParseFloat(m[1], 64)
		p, perr := strconv.ParseFloat(m[2], 64)
		if ierr != nil || perr != nil || math.IsNaN(i) || math.IsNaN(p) {
			continue
		}
		ok = true
		if i <= silenceFloor || math.IsInf(p, 0) || math.IsInf(i, 0) {
			continue // nothing above the gate in this part
		}
		if out.Silent {
			out = Result{Integrated: i, TruePeak: p}
			continue
		}
		out.Integrated = math.Max(out.Integrated, i)
		out.TruePeak = math.Max(out.TruePeak, p)
	}
	return out, ok
}

// tail is a writer that keeps the last max bytes written to it.
type tail struct {
	max int
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*t.max {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string { return string(t.buf) }

// toolMessage is ffmpeg's own last words on one line, else the exec error.
func toolMessage(stderr string, err error) string {
	msg := strings.Join(strings.Fields(stderr), " ")
	if msg == "" {
		return err.Error()
	}
	if len(msg) > maxToolMessage {
		msg = "…" + strings.ToValidUTF8(msg[len(msg)-maxToolMessage:], "")
	}
	return msg
}
