// Package keyframes indexes a video file's keyframe (IDR) timestamps by
// reading packet headers, not decoding frames.
//
// It exists for the video cutter: a lossless (-c copy) cut can only begin
// on a keyframe the file already has, and the gap between keyframes is not
// uniform even within one file (measured 1.48s-10.00s inside a single
// clip — the video cutter item's finding 1), so nowhere is it safe to
// compute "the next keyframe" arithmetically from an assumed or averaged
// GOP size. It has to be read from the file.
//
// This is deliberately a separate probe from internal/mediainfo.Probe,
// which runs on every scanned file and must not grow a whole-file read —
// see Index's own doc comment.
//
// Rationale a future change here should read first:
// TC-0123 — in particular why
// this exists despite internal/hls/playlist.go's own refusal of the same
// probe, the -read_intervals seek-to-preceding-keyframe surprise, and real
// timings re-measured against the maintainer's library.
package keyframes

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/nice"
)

// maxToolMessage mirrors internal/mediainfo's own bound: these strings can
// end up in a logged error, and a tool having a bad day can produce a great
// deal of stderr.
const maxToolMessage = 300

// Available reports whether ffprobe can be found on PATH. Mirrors
// mediainfo.Available/thumbembed.Available/chapterwrite.Available; kept as
// its own exec.LookPath call rather than importing one of those packages,
// since none of them is otherwise a dependency of this one.
func Available() bool {
	_, err := exec.LookPath("ffprobe")
	return err == nil
}

// Window narrows a probe to one time range, in seconds. The zero Window
// means the whole file.
//
// Stage 3 (the web cutter) never sets this — it always indexes the whole
// file up front. It exists anyway because a bounded probe is measurably
// fast (-read_intervals "0%+60" cost 0.26s against a 636MB file, versus a
// whole-file SMB read that can run into minutes — the item's finding 3),
// and reaching for it later should not need a second endpoint or a second
// package.
type Window struct {
	set       bool
	From, Dur float64 // seconds; Dur is the interval length, not an end time
}

// NewWindow builds a bounded Window covering [from, from+dur).
func NewWindow(from, dur float64) Window {
	return Window{set: true, From: from, Dur: dur}
}

// interval renders the window as an ffprobe -read_intervals spec:
// "START%END", read from START up to the absolute time END = From+Dur.
//
// ⚠️ Never the relative "START%+DURATION" form: ffprobe counts that
// duration from the keyframe it seeks back to, not from START, so the
// window silently ended (START - preceding keyframe) seconds early. A smart
// cut whose in-point sat 3s past a keyframe lost the keyframe 0.5s before
// its out-point that way and re-encoded an 8.8s tail instead of 0.5s
// (TC-0130, "2026-09-25").
//
// ⚠️ ffprobe seeks to the nearest keyframe at or before START before it
// starts reading, so that keyframe's own timestamp can appear in the
// result even though it is earlier than START — measured directly while
// building this package. That is a feature for this package's purpose
// (the caller almost always wants to know about the keyframe bracketing
// its window, not just the ones strictly inside it), but it means a
// caller must not assume every returned timestamp is >= From.
func (w Window) interval() string {
	return strconv.FormatFloat(w.From, 'f', -1, 64) + "%" + strconv.FormatFloat(w.From+w.Dur, 'f', -1, 64)
}

// Index returns the presentation timestamps (seconds, ascending) of every
// keyframe in path's first video stream.
//
// It reads packet headers only (-show_entries packet=pts_time,flags,
// keeping only packets flagged K), never decoding a frame: the item's
// finding 2 measured this 38x faster than the equivalent
// "-skip_frame nokey" frame-decode form for an identical answer, on the
// same 578-keyframe file (3.468s vs 0.091s). Anyone reaching for the frame
// form because it reads more naturally is paying a 38x bill for nothing.
//
// This is still an I/O-bound, whole-file read when window is the zero
// Window (finding 3: 0.17s warm-cache local, 5.2s cold, 6.1s over SMB for
// a 38MB file — extrapolating to ~160s for a 1GB file on the maintainer's
// SMB shares). A caller serving an interactive request must not block on
// this without a plan for that case; see internal/server/keyframes.go.
//
// Runs under nice.CommandContext, the same courtesy every other heavy
// subprocess in this codebase gets — this is less urgent than a request a
// user is actively waiting on, the same reasoning hover-preview frame
// renders already apply.
func Index(ctx context.Context, path string, window Window) ([]float64, error) {
	args := []string{"-v", "error", "-select_streams", "v:0"}
	if window.set {
		args = append(args, "-read_intervals", window.interval())
	}
	args = append(args, "-show_entries", "packet=pts_time,flags", "-of", "csv=p=0", path)

	cmd := nice.CommandContext(ctx, "ffprobe", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe %s: %s", path, toolMessage(stderr.String(), err))
	}
	return parseIndex(out)
}

// leadingProbePackets bounds LeadingStart's read: a keyframe's leading
// pictures immediately follow it in decode order, and even a long
// B-pyramid has far fewer than this.
const leadingProbePackets = 48

// LeadingStart returns the earliest presentation time among keyframe k's
// leading pictures, or k itself when it has none. A leading picture is
// decoded after its keyframe but shown before it; in open-GOP HEVC (RASL)
// it also references frames before the keyframe. So a stream copy that
// stops at k cannot include the frames shown in [LeadingStart(k), k) —
// they come after k in the file and depend on it — and whatever ends
// there must re-encode them (internal/smartcut's tail).
//
// Reads only a few dozen packet headers starting at k.
func LeadingStart(ctx context.Context, path string, k float64) (float64, error) {
	// k plus 2µs: ffprobe's six-decimal k can sit a hair under the real
	// timestamp, and a seek before a keyframe starts at the one before.
	from := strconv.FormatFloat(k+0.000002, 'f', 6, 64)
	cmd := nice.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-read_intervals", from+"%+#"+strconv.Itoa(leadingProbePackets),
		"-show_entries", "packet=pts_time,flags", "-of", "csv=p=0", path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("ffprobe %s: %s", path, toolMessage(stderr.String(), err))
	}
	return parseLeadingStart(out, k), nil
}

// parseLeadingStart finds keyframe k in a decode-order packet listing and
// returns the earliest pts among the packets right after it that show
// before it, or k when there are none (or k isn't found).
func parseLeadingStart(out []byte, k float64) float64 {
	start, found := k, false
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		ptsStr, flags, ok := strings.Cut(strings.TrimSpace(line), ",")
		if !ok {
			continue
		}
		t, err := strconv.ParseFloat(ptsStr, 64)
		if err != nil {
			continue
		}
		if !found {
			found = strings.HasPrefix(flags, "K") && t > k-0.001 && t < k+0.001
			continue
		}
		if t >= k {
			break // the first trailing picture: leading pictures all precede it
		}
		start = min(start, t)
	}
	return start
}

// parseIndex decodes ffprobe's `-of csv=p=0` packet listing into a sorted
// list of keyframe timestamps. Split from Index so the parsing is
// unit-testable without invoking ffprobe, the way mediainfo.parseProbe is.
//
// Each line is "pts_time,flags" (e.g. "10.000000,K__"); a keyframe's flags
// start with "K". Packets are not guaranteed to arrive in presentation
// order (B-frame reordering means decode order and presentation order
// differ), so the result is sorted rather than assumed to already be in
// ascending order — even though every keyframe sampled while planning this
// package happened to come out that way already.
func parseIndex(out []byte) ([]float64, error) {
	var times []float64
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		comma := strings.LastIndex(line, ",")
		if comma < 0 {
			continue // malformed line; skip rather than fail the whole probe
		}
		ptsStr, flags := line[:comma], line[comma+1:]
		if !strings.HasPrefix(flags, "K") {
			continue
		}
		t, err := strconv.ParseFloat(ptsStr, 64)
		if err != nil {
			continue // "N/A" or similar; skip rather than fail the whole probe
		}
		times = append(times, t)
	}
	sort.Float64s(times)
	return times, nil
}

// toolMessage renders a failed exec as a one-line explanation: the tool's
// own stderr when it said something, else the exec error. Same shape as
// mediainfo.toolMessage and tagwrite's kid3-cli handling.
func toolMessage(stderr string, err error) string {
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		return err.Error()
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > maxToolMessage {
		msg = msg[:maxToolMessage] + "…"
	}
	return msg
}
