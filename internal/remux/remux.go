// Package remux runs an ffmpeg remux to a temp file and atomically commits
// it, preserving the source's filesystem attributes.
//
// Everything that rewrites a media file's container goes through here: chapter
// and subtitle edits, cuts, encodes, conversions, repairs. They all need the
// same dance: temp beside the destination, cleanup on failure, ffmpeg, the
// original's metadata, an optional fix-up pass, atomic rename, attribute
// restore. Only the ffmpeg arguments and the fix-up differ, so those are the
// caller's to supply and everything else lives here.
//
// ffmpeg writes only the tags it has a name for, so from one MP4 to another Run
// carries the original's metadata over whole (mp4tags.CarryMetadata, TC-0256):
// tags, rating, cover, camera, location, XMP. A caller must not put tags back
// itself, nor ask for "-movflags +faststart": every MP4 comes out with its
// index first.
//
// An edit that only adds or removes tracks sets Tracks instead, and nothing else
// in the file is written again.
//
// Getting any step wrong is quietly destructive — a temp left in the library
// gets indexed, a missed attribute restore silently makes a video private to
// the server user and resets its date — which is the reason this is one
// implementation rather than three.
package remux

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/fsattr"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/nice"
)

// Available reports whether ffmpeg can be found on PATH.
func Available() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// Spec describes one remux. Src and Dst may name the same file (an in-place
// rewrite) or different ones (a container conversion).
type Spec struct {
	// Src is the input file. Its filesystem attributes are captured before
	// the remux and restored onto Dst after the commit.
	Src string
	// Dst is where the finished file is renamed. Empty means Src, i.e. an
	// in-place rewrite.
	Dst string

	// Label names the operation in error messages ("chapter", "metadata").
	Label string
	// Prefix names the temp file, without its leading dot ("chapout").
	Prefix string

	// SrcArgs are input-side arguments placed immediately before "-i" Src
	// — the only place ffmpeg accepts "-ss" as a *seek* rather than a
	// packet filter. internal/videocut is why this exists: an output-side
	// "-ss"/"-to" (i.e. inside Args, after "-i") silently mis-trims a
	// -c copy cut on any source with B-frames, because ffmpeg's output
	// packet filter compares against decode timestamps, which run negative
	// at the start of a GOP with B-frame reordering — measured directly
	// while building the video cutter, on both a synthetic fixture and a
	// real iPhone .mov. An input-side "-ss" seeks (to the keyframe at or
	// before the requested time, exactly the same well-documented quirk
	// internal/keyframes.Window.interval already relies on) rather than
	// filtering, and sidesteps the whole problem.
	SrcArgs []string
	// Inputs are extra "-i" sources appended after Src, for callers that
	// mux in a second file such as an ffmetadata sidecar.
	Inputs []string
	// InputOpts are input-side arguments for the Inputs, by position: InputOpts[i]
	// goes immediately before the "-i" of Inputs[i]. Shorter than Inputs is fine.
	// smartcut sets "-display_rotation" on its joined video this way.
	InputOpts [][]string
	// Args are the output-side arguments: stream maps and codecs. Not
	// "-movflags +faststart", which Run sees to.
	Args []string
	// Format is the "-f" muxer. Empty derives it from Dst's extension.
	Format string

	// Tracks, when set, makes this an edit of Src's tracks: ffmpeg gets only
	// Inputs and writes only the new tracks (no Args, no ffmpeg), and they are
	// joined to Src's own boxes, which stay as they are (mp4tags.EditTracks).
	// It is given the file whose track ids to name. That is Src, unless Src is
	// one that ffmpeg has to write anew first: fragmented or incomplete.
	Tracks func(file string) (mp4tags.TrackEdit, error)

	// Fixup, when set, runs against the finished temp file, metadata
	// included, before it is committed: a check or a last change whose
	// failure must leave the original untouched.
	Fixup func(tmp string) error

	// OnOutput, when set, is called with each line ffmpeg writes to
	// stderr as the process runs, live rather than only at the end — the
	// same reason internal/whisper's stderrSink scans rather than
	// buffers. Under the unconditional "-v error" this is diagnostic
	// output only (warnings and the eventual failure text), never
	// progress: that rides OnProgress instead, on the stream -v error
	// leaves free. Job-queue item stage 5's per-job log is the reader.
	OnOutput func(line string)
	// OnProgress, when set, is called as ffmpeg reports how far into the
	// output it has encoded, in elapsed seconds — never a percentage,
	// because Run has no opinion on the denominator; see Duration.
	OnProgress func(sec float64)
	// Duration is the source's known length in seconds, for a caller that
	// wants to turn OnProgress's elapsed seconds into a percentage. Zero
	// means unknown (job-queue item finding 3: not every caller has
	// already probed one) — Run does not use this itself, so an unset
	// Duration changes nothing about the remux; a caller that leaves it
	// zero is expected to report elapsed time instead of a percentage.
	Duration float64
}

// dst resolves Dst, defaulting to Src.
func (s Spec) dst() string {
	if s.Dst == "" {
		return s.Src
	}
	return s.Dst
}

// Run performs the remux described by s.
//
// The original is left untouched unless the whole operation succeeds: the
// output is built as a temp file and only renamed into place at the very
// end, and any earlier failure removes it.
func Run(ctx context.Context, s Spec) error {
	if s.Src == "" {
		return fmt.Errorf("remux: no source")
	}
	dst := s.dst()

	// The temp lives beside the *destination* so the commit is a rename
	// within one filesystem, which is what makes it atomic.
	dir := filepath.Dir(dst)

	// Captured before the remux, applied after the rename: the temp is
	// created at mode 0600 with its own fresh mtime, so without this a
	// remux would silently make a world-readable video private to the
	// server user and destroy its modification date.
	restoreAttrs, _ := fsattr.PreserveTo(s.Src, dst)

	outName, err := s.temp(dir)
	if err != nil {
		return err
	}

	// From here on, remove the output temp unless it is successfully
	// renamed over the destination.
	committed := false
	defer func() {
		if !committed {
			os.Remove(outName)
		}
	}()

	if s.Tracks != nil {
		err = s.editTracks(ctx, dir, outName)
	} else {
		err = s.write(ctx, outName)
	}
	if err != nil {
		return err
	}
	if s.Fixup != nil {
		if err := s.Fixup(outName); err != nil {
			return err
		}
	}

	if err := os.Rename(outName, dst); err != nil {
		return fmt.Errorf("replacing original: %w", err)
	}
	committed = true
	restoreAttrs()
	return nil
}

// temp makes an empty work file in dir. The leading dot matters: the scan walk
// skips dotfiles, so a temp is never indexed even if the process dies before
// cleanup. The real extension is kept so tooling that sniffs by name behaves.
func (s Spec) temp(dir string) (string, error) {
	f, err := os.CreateTemp(dir, "."+s.Prefix+"-*"+filepath.Ext(s.dst()))
	if err != nil {
		return "", err
	}
	return f.Name(), f.Close()
}

// editTracks writes Src with its tracks edited to outName.
func (s Spec) editTracks(ctx context.Context, dir, outName string) error {
	src := s.Src
	if !mp4tags.CanEditTracks(src) {
		again, err := s.temp(dir)
		if err != nil {
			return err
		}
		defer os.Remove(again)
		maps, err := mp4tags.MapAll(src)
		if err != nil {
			return err
		}
		relay := s
		relay.Inputs, relay.InputOpts = nil, nil
		relay.Args = append(maps, "-map_metadata", "0", "-c", "copy")
		if err := relay.write(ctx, again); err != nil {
			return err
		}
		src = again
	}
	edit, err := s.Tracks(src)
	if err != nil {
		return err
	}
	add := ""
	if len(s.Args) > 0 {
		if add, err = s.temp(dir); err != nil {
			return err
		}
		defer os.Remove(add)
		only := s
		only.Src = ""
		if err := only.write(ctx, add); err != nil {
			return err
		}
	}
	if err := mp4tags.EditTracks(src, add, outName, edit); err != nil {
		return fmt.Errorf("%s: %w", s.Label, err)
	}
	return nil
}

// write runs ffmpeg and, from one MP4 to another, carries the metadata over.
// Without a Src the inputs are Inputs alone.
func (s Spec) write(ctx context.Context, outName string) error {
	format := s.Format
	if format == "" {
		format = MuxFormat(s.dst())
	}
	// "-progress pipe:1" puts ffmpeg's key=value progress stream on
	// stdout, which is otherwise idle under "-v error" — so this adds a
	// consumer rather than taking one away from anything. It is a global
	// option and goes up front with the others for that reason, not
	// because placement affects behavior.
	args := []string{"-v", "error", "-y", "-progress", "pipe:1"}
	args = append(args, s.SrcArgs...)
	if s.Src != "" {
		args = append(args, "-i", s.Src)
	}
	for i, in := range s.Inputs {
		if i < len(s.InputOpts) {
			args = append(args, s.InputOpts[i]...)
		}
		args = append(args, "-i", in)
	}
	args = append(args, s.Args...)
	// CarryMetadata puts the index first itself, in the same pass.
	mp4 := format == "mp4" || format == "mov"
	carry := mp4 && s.Src != "" && mp4tags.HasMovie(s.Src)
	if mp4 && !carry {
		args = append(args, "-movflags", "+faststart")
	}
	args = append(args, "-f", format, outName)

	// nice.CommandContext, not exec.CommandContext directly: a conversion
	// pass can run for minutes over a whole library (and is now also on the
	// hot path of a sync, per-track), and should not compete at full
	// priority with everything else the machine runs. Still interruptible —
	// nice(1) execs into ffmpeg rather than forking, so context
	// cancellation reaches the same single PID either way.
	cmd := nice.CommandContext(ctx, "ffmpeg", args...)
	errSink := &lineSink{onLine: s.OnOutput}
	cmd.Stderr = errSink
	cmd.Stdout = &progressSink{onProgress: s.OnProgress}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg %s remux failed: %v: %s", s.Label, err, errSink.tail())
	}

	if carry {
		if err := mp4tags.CarryMetadata(s.Src, outName); err != nil {
			return fmt.Errorf("%s: %w", s.Label, err)
		}
	}
	return nil
}

// maxErrTailBytes bounds how much of a failing remux's stderr is kept for
// the error message. Generous — a real ffmpeg failure under "-v error"
// prints a handful of diagnostic lines — but this is process memory held
// for the run's whole duration, and a pathological wall of warnings must
// not be kept in full.
const maxErrTailBytes = 64 * 1024

// lineSink is Run's stderr writer: it forwards each complete line to
// OnOutput live, modelled on internal/whisper's stderrSink for the same
// reason that package gives — waiting for exit would deliver every line
// at once, after they stopped being useful — while separately keeping a
// bounded *byte* tail (not a joined line list) for the failure-path error
// message.
//
// The byte tail, not lines, is what keeps the error string's current
// shape: CombinedOutput() used to hand callers strings.TrimSpace of the
// raw output verbatim, newlines and all, and every caller's error text
// flows into library_events and telemetry — operators have learned to
// read that shape. A real failure's output is far under maxErrTailBytes,
// so tail() reproduces it exactly; only a pathological case is actually
// truncated.
type lineSink struct {
	onLine func(string)

	pending []byte // bytes since the last newline, scanned for onLine
	raw     []byte // bounded raw bytes, for the eventual error message
}

func (s *lineSink) Write(p []byte) (int, error) {
	s.raw = append(s.raw, p...)
	if over := len(s.raw) - maxErrTailBytes; over > 0 {
		s.raw = s.raw[over:]
	}
	if s.onLine != nil {
		s.pending = append(s.pending, p...)
		for {
			i := bytes.IndexByte(s.pending, '\n')
			if i < 0 {
				break
			}
			line := strings.TrimRight(string(s.pending[:i]), "\r")
			s.pending = s.pending[i+1:]
			if line != "" {
				s.onLine(line)
			}
		}
	}
	return len(p), nil
}

// tail returns the trimmed byte tail, in CombinedOutput()'s old shape.
func (s *lineSink) tail() string {
	return strings.TrimSpace(string(s.raw))
}

// outTimeUsPrefix is the "-progress" key this cares about. ffmpeg's
// progress stream reports several keys per block (frame=, fps=, bitrate=,
// …, terminated by progress=continue/end); out_time_us is the one that
// answers "how far into the output are we", in microseconds, regardless
// of codec or frame rate.
const outTimeUsPrefix = "out_time_us="

// progressSink is Run's stdout writer under "-progress pipe:1": it scans
// for out_time_us= and reports the elapsed seconds to OnProgress. Nothing
// here is kept for an error message — that is lineSink's job, on stderr,
// which is exactly why the two are separate writers rather than one
// scanning both streams the way whisper's single stderrSink can.
// ProgressWriter is an io.Writer for an ffmpeg run's stdout under
// "-progress pipe:1": it reports each out_time as seconds to onProgress,
// the same parsing Spec.OnProgress gets. For a caller running ffmpeg
// itself (internal/smartcut's segment encodes) rather than through Run.
func ProgressWriter(onProgress func(sec float64)) io.Writer {
	return &progressSink{onProgress: onProgress}
}

type progressSink struct {
	onProgress func(sec float64)

	pending []byte
}

func (s *progressSink) Write(p []byte) (int, error) {
	if s.onProgress == nil {
		return len(p), nil
	}
	s.pending = append(s.pending, p...)
	for {
		i := bytes.IndexByte(s.pending, '\n')
		if i < 0 {
			break
		}
		line := string(s.pending[:i])
		s.pending = s.pending[i+1:]
		v, ok := strings.CutPrefix(line, outTimeUsPrefix)
		if !ok {
			continue
		}
		// Unset/unknown reads as "N/A" early in a run; anything that
		// doesn't parse as a non-negative integer is skipped rather than
		// reported as a bogus position.
		us, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || us < 0 {
			continue
		}
		s.onProgress(float64(us) / 1e6)
	}
	return len(p), nil
}

// StreamSpec describes an ffmpeg transcode whose output is piped straight
// to a writer rather than committed to a file — for a caller serving the
// result directly into an HTTP response instead of replacing something on
// disk. There is no Dst, no temp file and no rename: unlike Run, a failure
// partway through may already have written bytes to Out. That is an
// accepted cost of never writing a streamed byte to disk rather than a bug
// to engineer around here — see the caller.
//
// Deliberately no OnOutput/OnProgress/Duration here, unlike Spec. Run's
// progress rides "-progress pipe:1" on ffmpeg's stdout precisely because
// -v error leaves stdout idle; Stream's stdout already carries the media
// payload itself (below), so there is no free channel left for a second
// stream to ride, and this is not a limitation stage 2 papers over — see
// job-queue item stage 2's own note on the point.
type StreamSpec struct {
	// Src is the input file.
	Src string
	// Label names the operation in error messages ("sync cap").
	Label string
	// Args are the output-side arguments: stream maps, codecs. The caller
	// owns these entirely, same as Spec.Args.
	Args []string
	// Format is the "-f" muxer. Required — unlike Run, there is no
	// destination filename here to derive one from.
	Format string
	// Out is where ffmpeg's stdout is written.
	Out io.Writer
}

// Stream runs the transcode described by s, writing straight to s.Out.
// nice-wrapped and cancellable exactly like Run, but skips every step that
// exists only to make Run's commit atomic (temp file, rename, attribute
// restore) — there is no destination file for any of that to apply to.
func Stream(ctx context.Context, s StreamSpec) error {
	if s.Src == "" {
		return fmt.Errorf("remux: no source")
	}
	if s.Format == "" {
		return fmt.Errorf("remux: no format")
	}
	args := []string{"-v", "error", "-i", s.Src}
	args = append(args, s.Args...)
	args = append(args, "-f", s.Format, "pipe:1")

	// nice.CommandContext for the same reason Run uses it: this now runs
	// on the hot path of a device sync, and should not compete at full
	// priority with everything else the machine runs.
	cmd := nice.CommandContext(ctx, "ffmpeg", args...)
	cmd.Stdout = s.Out
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg %s stream failed: %v: %s", s.Label, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// MuxFormat picks the ffmpeg muxer for an output path. ffmpeg guesses the
// muxer from the file name, and the temp file's dot-prefix can confuse that
// guess, so it is always forced from the real extension. MP4-container
// video (mp4/m4v/mov) all use the mov muxer family; .mov selects the
// QuickTime flavour and everything else the MP4 one.
func MuxFormat(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mov":
		return "mov"
	default:
		return "mp4"
	}
}
