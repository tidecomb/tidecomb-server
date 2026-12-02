// Package smartcut performs a frame-exact video trim: unlike
// internal/videocut's plain lossless cut, Start and End need not land on a
// keyframe at all. It gets there by re-encoding only the slivers a
// keyframe-only cut cannot reach — a head from Start to the next keyframe,
// and a tail from the previous keyframe to End — and stream-copying
// everything in between, then joining the three with ffmpeg's concat
// demuxer. This is the video cutter item's stage 7, deliberately last and
// ungated (decision 3): the maintainer already knows the pain of not
// having it, but it is the riskiest part of the item and must not delay
// the simple cutter that covers the common case.
//
// The tracker item's own plan named the hard parts up front, and this
// package exists because of two of them:
//
//   - "Use a stage-4 profile for the two encoded segments, so the
//     re-encode is a named choice with known settings" turned out to only
//     be half-true. A profile's CRF and AudioBitrate carry straight
//     through (Write's own profile parameter), but its Codec field does
//     not: ffmpeg's concat demuxer stitches the three segments into one
//     continuous elementary stream with "-c copy" at the join, which is
//     only ever valid if the whole file speaks one codec. The copied
//     middle is the source's own codec, so the head/tail *must* be
//     re-encoded in that same codec regardless of what the chosen
//     profile's own Codec field says — see encodeprofile.CodecFromFFprobeName.
//     A profile picked for a different codec than the source still applies (CRF, audio
//     bitrate), just not its own codec choice; there is nothing to
//     silently get wrong here because encodeprofile.CodecFromFFprobeName
//     is the one and only place that number is decided, and it is
//     deliberately not Profile.Codec.
//
//   - The encode UI overhaul tracker item (2026-09-22) later retired
//     encodeprofile.Quality (the old low/medium/high enum) entirely, in
//     favor of a raw CRF field on Profile. This package needed no change
//     for that beyond the mechanical Quality->CRF field rename above:
//     Write already treated Quality/CRF as an opaque number to carry
//     through, never as something it parsed or mapped itself — the actual
//     decoupling work landed in internal/server/videocut.go's
//     resolveSmartCutProfile, which used to call encodeprofile.ParseQuality
//     directly and now owns a small private wire-literal ("high"/"medium"/
//     "low") to CRF mapping of its own instead.
//
//   - "Matching the encoded segments' parameters to the copied middle
//     closely enough that the concat is valid at all" is the reason every
//     segment is muxed through a throwaway MPEG-TS intermediate rather
//     than joined as MP4/MOV directly. An MP4-family container stores a
//     stream's parameter sets (SPS/PPS) once, out of band, in its own
//     'avcC'/'hvcC' box; concatenating MP4 segments whose parameter sets
//     differ (an ordinary re-encode's SPS is not byte-identical to the
//     source camera's own) has nothing to update them mid-file. MPEG-TS
//     carries parameter sets in-band, repeated per keyframe, which is
//     exactly what lets a decoder pick up a genuinely new SPS/PPS midway
//     through a single continuous stream — the standard ffmpeg technique
//     for joining segments from different encodes, not an invention of
//     this package. The copied middle segment needs an explicit
//     "*_mp4toannexb" bitstream filter to get there (its packets are still
//     in the source's own length-prefixed MP4 form); a freshly encoded
//     head/tail segment does not, because ffmpeg's own mpegts muxer
//     already emits Annex-B when encoding straight to that format.
//
// A cut this package cannot verify refuses outright rather than writing a
// subtly broken file or silently falling back to a different cut the user
// did not ask for (decision 2's "never quietly..." — see Write's own doc
// comment on verification). The one case Write never needs any of this
// for is a Range that already lands on a keyframe at both ends: it
// delegates straight to videocut.Write, so a smart cut is a strict
// superset of a plain lossless one rather than a second, slower path for
// the case the plain cutter already handles perfectly.
//
// ⚠️ An open-GOP keyframe splices only once its leading pictures are
// dropped. An HEVC CRA keyframe is usually followed, in decode order, by
// RASL pictures: shown before the keyframe, and referencing frames from
// before it. A stream copy starting at the keyframe still carries them, so
// after a re-encoded head their references point into the head ("Could not
// find ref with POC N"). Their time belongs to the head, which already
// covers it, so the copied middle drops every packet timed before its
// first keyframe (the "noise=drop" bitstream filter). Every keyframe can
// then follow a re-encoded head, and the head never has to run past one.
// Later keyframes keep their leading pictures: those references are inside
// the copy. This is common, not Apple-specific: iPhone footage, HandBrake,
// Shotcut and our own libx265 Encode all produce it (open GOP is x265's
// default). Write still decodes the joined result as a backstop.
//
// ⚠️ Every boundary leans away from the frame it must not cross
// (videocut.SeekBias, videocut.CopyStart). Rendering them at the exact
// frame time, truncated to milliseconds, started the copied middle one
// keyframe early whenever a keyframe's time wasn't a whole millisecond,
// duplicating footage and breaking the decode.
//
// ⚠️ A smart cut never becomes a whole-range re-encode. When no keyframe
// inside the range leaves room for a copied middle, or the joined result fails its
// decode check, Write refuses (ErrNothingToCopy, ErrVerificationFailed).
// It used to fall back to re-encoding the whole range, which turned a
// "cut" into an "encode": a real 81s cut of a CRF-28-class source came out
// at CRF 22, 3× the size, with generational loss over the whole clip.
// Someone who wants a full re-encode has Encode….
//
// Rationale of record: TC-0130.
package smartcut

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/keyframes"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/nice"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
	"github.com/tidecomb/tidecomb-server/internal/x265"
)

// ErrUnsupportedCodec reports a source video codec this package has no
// re-encode mapping for (see encodeprofile.CodecFromFFprobeName) — vp9,
// av1, mpeg4 and the like. Only raised when a smart cut actually needs to
// re-encode something; a Range that is already keyframe-aligned at both
// ends never reaches this check (Write delegates to videocut.Write
// instead, which has no codec restriction of its own).
var ErrUnsupportedCodec = errors.New("smartcut: source video codec has no re-encode mapping (h264/hevc only)")

// ErrVerificationFailed reports that Write's own post-assembly structural
// check did not pass. Nothing is committed when this is returned — see
// Write's own doc comment.
var ErrVerificationFailed = errors.New("smartcut: could not verify the frame-exact result; refusing rather than write a subtly-broken file")

// ErrNothingToCopy reports a range with no keyframe leaving room for a
// copied middle (it fits inside one GOP): honoring it would mean
// re-encoding all of it, which a smart cut never does (see the package
// doc). Nothing is written.
var ErrNothingToCopy = errors.New("smart cut refused: nothing in this range can be copied losslessly, so it would have to re-encode all of it")

// windowMargin pads the keyframe probe window (keyframes.NewWindow) past
// the requested range. keyframes.Window's own doc comment already records
// that ffprobe's "-read_intervals" stop boundary is a hard presentation
// timestamp (From+Dur), so a window of exactly (End-Start) already reaches
// End — this margin exists only to absorb ordinary floating-point/muxer
// rounding at that boundary, not the video cutter item's finding-1 GOP
// gaps (up to a measured 10.00s), which handleCut's own keyframeCheckWindow
// exists to absorb for a different, near-zero-duration probe. Getting this
// wrong in the *small* direction would silently mistake a real boundary
// keyframe for absent, forcing an unnecessary re-encode of a sliver that a
// plain copy could have handled — annoying, never incorrect.
const windowMargin = 2.0

// durationTolerance bounds Write's own post-assembly sanity check: the
// joined result's reported duration must land within this many seconds of
// the requested (End-Start). It is deliberately generous relative to a
// single frame (the "up to one frame" slop videocut.Args' own doc comment
// already accepts for an ordinary lossless cut's End) because this result
// crosses two independently re-encoded seams rather than one plain copy
// boundary, and because this is a structural sanity check meant to catch a
// badly broken assembly, not a frame-accuracy proof — that proof is a test
// concern (framemd5/timestamp comparison against a synthesized fixture,
// mirroring internal/videocut's own test technique), not a per-request
// runtime one.
const durationTolerance = 0.75

// Plan is pure, keyframe-only arithmetic: how far (if at all) a frame-exact
// [Range.Start, Range.End) departs from a plain lossless cut, given the
// file's own keyframe timestamps. It has no dependency on ffmpeg or the
// filesystem and is fully covered without either (video cutter item
// finding 18 — no web test setup, so this kind of math stays pure and
// pinned server-side).
type Plan struct {
	Range videocut.Range

	// WholeEncode is true when no keyframe leaves room for a positive-
	// length lossless middle (the range fits inside one GOP). Write refuses
	// such a plan with ErrNothingToCopy rather than re-encoding all of it.
	WholeEncode bool

	// The rest only matter when !WholeEncode.
	HeadEncode             bool // re-encode [Range.Start, MiddleStart)
	MiddleStart, MiddleEnd float64
	TailEncode             bool // re-encode [MiddleEnd, Range.End)

	// Notes is set by Write, not PlanCut: mediainfo.DropNote of the
	// streams a re-encoding cut could not carry (see streamPlan), "" when
	// it kept every audio and subtitle track. A keyframe-aligned cut
	// delegates to videocut.Write, which keeps them all.
	Notes string
}

// Describe is the plan as one line for a person: what was copied and what
// re-encoded, or why it was refused. Written to the job log and kept in job
// history.
func (p Plan) Describe() string {
	sec := func(t float64) string { return strconv.FormatFloat(t, 'f', 3, 64) }
	switch {
	case !p.NeedsEncode():
		return "both marks are on keyframes: every stream copied losslessly, nothing re-encoded"
	case p.WholeEncode:
		return fmt.Sprintf("refused: %ss–%ss has no keyframe inside it to copy from, so all of it would be re-encoded",
			sec(p.Range.Start), sec(p.Range.End))
	}
	parts := []string{}
	if p.HeadEncode {
		parts = append(parts, fmt.Sprintf("re-encode %ss–%ss", sec(p.Range.Start), sec(p.MiddleStart)))
	}
	parts = append(parts, fmt.Sprintf("copy %ss–%ss losslessly", sec(p.MiddleStart), sec(p.MiddleEnd)))
	if p.TailEncode {
		parts = append(parts, fmt.Sprintf("re-encode %ss–%ss", sec(p.MiddleEnd), sec(p.Range.End)))
	}
	return strings.Join(parts, ", then ")
}

// NeedsEncode reports whether realizing p requires any re-encoding at all.
// false means Range is already keyframe-aligned at both ends, and Write
// delegates straight to videocut.Write rather than running any of this
// package's own machinery.
func (p Plan) NeedsEncode() bool {
	return p.WholeEncode || p.HeadEncode || p.TailEncode
}

// PlanCut computes p for r against keyframeTimes (ascending seconds, as
// internal/keyframes.Index returns them).
//
// Only Start's own on-keyframe status ever changes what HeadEncode reports,
// and only End's changes TailEncode — mirroring videocut.OnKeyframe's own
// asymmetry (a lossless cut's End is never required to land on one; here,
// an End that already does is simply one less seam to encode across). A
// Start on a keyframe is snapped to that keyframe's own time
// (videocut.SnapToKeyframe), since the copy starts there.
func PlanCut(r videocut.Range, keyframeTimes []float64) Plan {
	if kf, ok := videocut.SnapToKeyframe(r.Start, keyframeTimes); ok {
		r.Start = kf
	}
	p := Plan{Range: r}

	middleStart := r.Start
	if !videocut.OnKeyframe(r.Start, keyframeTimes) {
		kf, ok := nextAtOrAfter(r.Start, keyframeTimes)
		if !ok {
			return Plan{Range: r, WholeEncode: true}
		}
		middleStart = kf
		p.HeadEncode = true
	}

	middleEnd := r.End
	if !videocut.OnKeyframe(r.End, keyframeTimes) {
		kf, ok := prevAtOrBefore(r.End, keyframeTimes)
		if !ok {
			return Plan{Range: r, WholeEncode: true}
		}
		middleEnd = kf
		p.TailEncode = true
	}

	if middleEnd <= middleStart {
		// No usable lossless middle — the two boundary keyframes coincide
		// or cross: the range fits inside one GOP.
		return Plan{Range: r, WholeEncode: true}
	}

	p.MiddleStart, p.MiddleEnd = middleStart, middleEnd
	return p
}

// endBeforeLeading moves p's copied middle to end at leading — where the
// leading pictures of the keyframe it ends on begin (keyframes.LeadingStart)
// — and re-encodes from there. Those frames are shown before that keyframe
// but stored after it and depend on it, so a copy that stops at the
// keyframe silently loses them (measured: 7 frames per seam on x265's
// open-GOP output). A middle left with nothing to copy becomes WholeEncode.
func (p Plan) endBeforeLeading(leading float64) Plan {
	if p.WholeEncode || !p.NeedsEncode() && leading >= p.Range.End-videocut.SeekBias {
		return p
	}
	middleStart, middleEnd := p.MiddleStart, p.MiddleEnd
	if !p.NeedsEncode() { // keyframe-aligned: the copy runs Start..End
		middleStart, middleEnd = p.Range.Start, p.Range.End
	}
	if leading >= middleEnd-videocut.SeekBias {
		return p
	}
	if leading <= middleStart {
		return Plan{Range: p.Range, WholeEncode: true}
	}
	p.MiddleStart, p.MiddleEnd, p.TailEncode = middleStart, leading, true
	return p
}

// nextAtOrAfter returns the smallest time in keyframeTimes that is >= t,
// and whether one exists. Only called once videocut.OnKeyframe(t, ...) has
// already reported false, so the result — if found — is a real head
// boundary strictly after t, not t itself.
func nextAtOrAfter(t float64, keyframeTimes []float64) (float64, bool) {
	i := sort.Search(len(keyframeTimes), func(i int) bool { return keyframeTimes[i] >= t })
	if i >= len(keyframeTimes) {
		return 0, false
	}
	return keyframeTimes[i], true
}

// prevAtOrBefore returns the largest time in keyframeTimes that is <= t,
// and whether one exists.
func prevAtOrBefore(t float64, keyframeTimes []float64) (float64, bool) {
	i := sort.Search(len(keyframeTimes), func(i int) bool { return keyframeTimes[i] > t })
	if i == 0 {
		return 0, false
	}
	return keyframeTimes[i-1], true
}

// Available reports whether ffmpeg/ffprobe can be found on PATH.
func Available() bool {
	return videocut.Available() && keyframes.Available()
}

// middleFilter is the copied middle's packet selection, by each packet's
// own timestamp (the copy's clock starts at zero on its first keyframe;
// CopyStart puts it a couple of microseconds early):
//
//   - It drops everything before that keyframe: its leading pictures (open
//     GOP), which reference frames before it and whose time the re-encoded
//     head already covers (see the package doc). A leading picture is at
//     least one frame (2ms at 500fps) early, so -SeekBias separates them.
//   - It drops everything from length onward, which is where the tail (or
//     the range) begins.
//
// ⚠️ "-t" can't do the second job. The MPEG-TS muxer shifts the copy's
// timestamps forward past its negative ones (the leading pictures, and
// B-frame decode delay), and "-t" is measured on the shifted clock, so it
// ended the middle ~0.24s early on x265 output: 7 frames silently missing
// at every seam. "-t" stays only as a read limit (copyReadMargin).
//
// The comma inside the expression is escaped for ffmpeg's bitstream-filter
// list.
func middleFilter(length float64) string {
	return fmt.Sprintf(`noise=drop=lt(pts*tb\,-%s)+gte(pts*tb\,%s)`,
		videocut.FormatSeconds(videocut.SeekBias), videocut.FormatSeconds(length-videocut.SeekBias))
}

// copyReadMargin is how far past the copied middle's end the copy reads, so
// the MPEG-TS clock shift can't stop it early; middleFilter drops the
// extra.
const copyReadMargin = 2.0

// annexbFilter names the bitstream filter that converts codec's MP4-form
// (length-prefixed) NAL units to Annex-B (start-code) form — see the
// package doc for why the copied middle segment needs this and a
// freshly-encoded head/tail does not.
func annexbFilter(codec encodeprofile.Codec) string {
	if codec == encodeprofile.CodecH264 {
		return "h264_mp4toannexb"
	}
	return "hevc_mp4toannexb"
}

// segmentEncodeArgs renders the video encode recipe for a head/tail
// segment muxed into the throwaway MPEG-TS intermediate, from
// encodeprofile.Args with four changes:
//
//   - No container tag ("-tag:v hvc1"): it only means anything at the real
//     MP4/MOV muxer, Write's final remux.
//   - The source's own pixel format instead of the profile's fixed
//     yuv420p. A stream can't change bit depth mid-track: an 8-bit head on
//     a 10-bit iPhone HDR middle made the decoder reject the middle.
//   - The source's colour signalling (range, primaries, transfer, matrix),
//     so the re-encoded edges render in the same colours as the copy —
//     without them an HLG source's edges were tagged as plain BT.709.
//   - "-fps_mode passthrough" instead of "cfr": every frame keeps its own
//     timestamp, as the copied middle's do.
//
// No audio: the final remux copies it (writeConcat).
func segmentEncodeArgs(codec encodeprofile.Codec, crf int, vf mediainfo.VideoFormat) []string {
	args := encodeprofile.Args(codec, crf, "")
	out := make([]string, 0, len(args)+10)
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-tag:v", "-c:a", "-b:a":
			i++ // also drop its value
			continue
		case "-fps_mode":
			// Keep each source frame's own timestamp. Encode's "cfr"
			// retimes a variable-frame-rate source, and filled the gap
			// before an in-point between two frames with a duplicate.
			out = append(out, "-fps_mode", "passthrough")
			i++
			continue
		case "-pix_fmt":
			if known(vf.PixFmt) {
				out = append(out, "-pix_fmt", vf.PixFmt)
				i++
				continue
			}
		}
		out = append(out, args[i])
	}
	for _, o := range []struct{ flag, v string }{
		{"-color_range", vf.Range}, {"-color_primaries", vf.Primaries},
		{"-color_trc", vf.Transfer}, {"-colorspace", vf.Space},
	} {
		if known(o.v) {
			out = append(out, o.flag, o.v)
		}
	}
	return out
}

// known reports whether an ffprobe format/colour value is set.
func known(v string) bool { return v != "" && v != "unknown" && v != "reserved" }

// runFFmpeg execs one ffmpeg pass under nice.CommandContext (the same
// courtesy every heavy subprocess in this codebase gets — this can run
// several times per smart cut, and none of it is more urgent than an
// interactive request already in flight elsewhere), reporting stderr on
// failure the same way remux.Run does.
func runFFmpeg(ctx context.Context, label string, args []string) error {
	return runFFmpegProgress(ctx, label, args, nil)
}

// runFFmpegProgress is runFFmpeg reporting ffmpeg's own position (seconds
// of output written) to onProgress, when set.
func runFFmpegProgress(ctx context.Context, label string, args []string, onProgress func(sec float64)) error {
	full := []string{"-v", "error", "-y"}
	if onProgress != nil {
		full = append(full, "-progress", "pipe:1")
	}
	full = append(full, args...)
	if os.Getenv("SMARTCUT_DEBUG") != "" {
		fmt.Fprintln(os.Stderr, "ZZARGS", label, strings.Join(full, " "))
	}
	cmd := nice.CommandContext(ctx, "ffmpeg", full...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if onProgress != nil {
		cmd.Stdout = remux.ProgressWriter(onProgress)
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg %s failed: %v: %s", label, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// newScratch creates an empty, uniquely-named file in dir matching
// pattern and returns its name, closing the handle immediately — ffmpeg
// (or, for the concat list, this package itself) writes the real content.
// The dot-prefixed ".tcsmartcut-" pattern this package always passes is
// registered in remux.TempPrefixes, so a scratch file orphaned by a
// process crash mid-cut is still collected by the maintenance sweep.
func newScratch(dir, pattern string) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	f.Close()
	return name, nil
}

// scratchFiles collects every intermediate this package creates so Write
// can remove them all in one deferred, best-effort sweep regardless of
// how it returns — none of them is ever the committed result (that is
// remux.Run's own temp, cleaned up by remux.Run itself).
type scratchFiles struct{ paths []string }

func (s *scratchFiles) add(dir, pattern string) (string, error) {
	p, err := newScratch(dir, pattern)
	if err != nil {
		return "", err
	}
	s.paths = append(s.paths, p)
	return p, nil
}

func (s *scratchFiles) cleanup() {
	for _, p := range s.paths {
		os.Remove(p)
	}
}

// concatQuote renders path as one ffconcat "file" directive's argument:
// single-quoted, with any embedded single quote escaped — the format
// ffmpeg's own concat demuxer documentation specifies. Every scratch path
// here lives in the source's own directory, which is a real library path
// a user may have named with an apostrophe in it (a real file, an
// unrelated bug once found the same way — never assume a media path is
// shell-safe).
func concatQuote(path string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// segment is one piece of the joined video and its exact length in the
// source.
type segment struct {
	path     string
	duration float64
}

// writeConcatList writes an ffconcat file listing segments in order, each
// with its exact duration. The concat demuxer offsets each file by the
// previous files' durations; without the directive it uses each file's
// probed duration, which MPEG-TS clock shifts (negative timestamps from
// leading pictures and B-frame delay) and container rounding throw off —
// measured as 0.3s and 1.8s gaps at the two seams of one cut.
func writeConcatList(path string, segments []segment) error {
	var b strings.Builder
	for _, seg := range segments {
		b.WriteString("file ")
		b.WriteString(concatQuote(seg.path))
		b.WriteString("\nduration ")
		b.WriteString(videocut.FormatSeconds(seg.duration))
		b.WriteString("\n")
	}
	return os.WriteFile(path, []byte(b.String()), 0o600)
}

// verify is Write's own post-assembly structural sanity check, run inside
// remux.Run's Fixup — i.e. against the finished temp file *before* it is
// committed, the only correct place for it (internal/remux's own package
// doc: a check after Run returns inspects a file that is already
// committed). It is deliberately not a frame-accuracy proof; see
// durationTolerance's own doc comment for why that is a test concern.
func verify(ctx context.Context, tmp string, r videocut.Range, want streamCounts) error {
	tech, err := mediainfo.Probe(tmp)
	if err != nil {
		return fmt.Errorf("probing assembled result: %w", err)
	}
	if tech.VideoCodec == "" {
		return fmt.Errorf("assembled result has no video stream")
	}
	if got := countStreams(tech.Streams); got != want {
		return fmt.Errorf("assembled result has %d audio / %d subtitle stream(s), cover %t; want %d / %d, cover %t",
			got.audio, got.subtitles, got.cover, want.audio, want.subtitles, want.cover)
	}
	wantDuration := r.End - r.Start
	if tech.Duration <= 0 || (tech.Duration-wantDuration) > durationTolerance || (wantDuration-tech.Duration) > durationTolerance {
		return fmt.Errorf("assembled result duration %.3fs is not within %.2fs of the requested %.3fs",
			tech.Duration, durationTolerance, wantDuration)
	}
	return decodeCheck(ctx, tmp)
}

// corruptionMarkers are decoder warnings a real ffmpeg decode emits for
// exactly the reference/POC corruption a mishandled concat can produce
// (see Write's own HEVC note) — found empirically against real iPhone
// HEVC footage, not documented anywhere ffprobe's own container-level
// checks above could see: the container reports plausible streams and a
// plausible duration on a file that does not actually decode past the
// first seam. Named specifically rather than "any stderr at all" because
// some content legitimately produces benign decoder chatter having
// nothing to do with corruption (real Dolby Vision source footage prints
// "Multiple Dolby Vision RPUs found in one AU. Skipping previous." even
// when decoding perfectly cleanly) — flagging on that too would refuse
// healthy files this package never actually re-encodes RPU metadata into
// in the first place.
var corruptionMarkers = []string{
	"Could not find ref with POC",
	"Error constructing the frame RPS",
	"No ref lists in the SPS",
	"Zero refs for a frame",
	"Skipping invalid undecodable NALU",
	"Too many refs in a short term RPS",
}

// decodeCheck actually decodes tmp's video (audio dropped — decoding it
// too would double the cost for no correctness signal this package cares
// about) and scans the decoder's own stderr for corruptionMarkers. This is
// the check that would have caught the HEVC concat corruption Write's own
// codec guard now avoids producing in the first place — ffprobe's
// container-level checks in verify above are blind to it, since a
// corrupt-mid-decode file still reports a perfectly plausible container.
func decodeCheck(ctx context.Context, tmp string) error {
	out, err := nice.CommandContext(ctx, "ffmpeg", "-v", "warning", "-i", tmp, "-an", "-f", "null", "-").CombinedOutput()
	if err != nil {
		return fmt.Errorf("decoding assembled result: %v: %s", err, strings.TrimSpace(string(out)))
	}
	for _, marker := range corruptionMarkers {
		if bytes.Contains(out, []byte(marker)) {
			return fmt.Errorf("assembled result does not decode cleanly (decoder reported %q)", marker)
		}
	}
	return nil
}

// verifyAndRestoreRating builds writeConcat's final remux.Spec.Fixup:
// verify first,
// then restore the star rating ffmpeg's mov/mp4 muxer drops on any remux —
// in that order, so a rating write is never applied to a result about to
// be refused anyway.
func verifyAndRestoreRating(ctx context.Context, r videocut.Range, want streamCounts, restoreRating *int) func(tmp string) error {
	return func(tmp string) error {
		if err := verify(ctx, tmp, r, want); err != nil {
			return fmt.Errorf("%w: %v", ErrVerificationFailed, err)
		}
		if restoreRating == nil || *restoreRating <= 0 {
			return nil
		}
		if err := tagwrite.Write(tmp, tagwrite.Fields{Rating: restoreRating}); err != nil {
			return fmt.Errorf("restoring rating after smart cut: %w", err)
		}
		return nil
	}
}

// WriteOptions carries the job-queue item's live-output hooks
// (TC-0132,
// stage 7) through to Write's own ffmpeg passes — the same shape
// scan.ApplyProfileOptions already wires into ApplyProfileFile's single
// remux.Run call (stage 5). The zero value wires neither, costing nothing
// on a caller with no job to report into — every existing test, and any
// future direct caller.
//
// OnOutput gets the Streams block, the plan, and one line per step.
// OnProgress covers the re-encoded head and tail together (duration is
// their combined length; each is at most one GOP, which can still be
// seconds of encoding). The copy and join passes are I/O only and report
// no progress.
type WriteOptions struct {
	OnOutput   func(line string)
	OnProgress func(sec, duration float64)
}

// Write realizes r out of src as a frame-exact cut, using profile's
// Quality/AudioBitrate for any segment it must re-encode (never its
// Codec field — see the package doc). dst may equal src for an in-place
// overwrite, exactly like videocut.Write; a different dst leaves src
// completely untouched, and so does a returned error in every case (either
// this package's own scratch work never reaches remux.Run, or remux.Run's
// own Fixup refuses before the atomic rename).
//
// Returns the Plan actually realized (even on error, once one has been
// computed) so a caller can log or report which shape of cut ran.
func Write(ctx context.Context, src, dst string, r videocut.Range, profile encodeprofile.Profile, restoreRating *int, opts WriteOptions) (Plan, error) {
	window := keyframes.NewWindow(r.Start, (r.End-r.Start)+windowMargin)
	times, err := keyframes.Index(ctx, src, window)
	if err != nil {
		return Plan{}, fmt.Errorf("smartcut: indexing keyframes: %w", err)
	}
	plan := PlanCut(r, times)
	r = plan.Range // Start snapped onto its keyframe, if it was on one
	if !plan.WholeEncode {
		endKF := plan.MiddleEnd
		if !plan.NeedsEncode() {
			endKF = r.End
		}
		leading, err := keyframes.LeadingStart(ctx, src, endKF)
		if err != nil {
			return plan, fmt.Errorf("smartcut: reading the end keyframe's leading pictures: %w", err)
		}
		plan = plan.endBeforeLeading(leading)
	}

	if !plan.NeedsEncode() {
		logSegment(opts, "smart cut plan: "+plan.Describe())
		// Already keyframe-aligned at both ends: nothing here does better
		// than the plain lossless cutter, which has its own container/
		// cover-art handling this package need not duplicate.
		return plan, videocut.Write(ctx, src, dst, r, restoreRating)
	}
	if plan.WholeEncode {
		logSegment(opts, "smart cut plan: "+plan.Describe())
		return plan, fmt.Errorf("%w — %s. Cut on keyframes instead, or use Encode… for a full re-encode",
			ErrNothingToCopy, strings.TrimPrefix(plan.Describe(), "refused: "))
	}

	if !videocut.Supported(src) {
		return plan, fmt.Errorf("%w: %s — convert it to .mp4 first (tidecomb convert)",
			videocut.ErrUnsupportedContainer, filepath.Ext(src))
	}
	tech, err := mediainfo.Probe(src)
	if err != nil {
		return plan, fmt.Errorf("smartcut: probing source: %w", err)
	}
	if strings.EqualFold(filepath.Ext(src), ".mov") && tech.CoverStreamIndex != nil {
		return plan, fmt.Errorf("%w — convert it to .mp4 first (tidecomb convert)", videocut.ErrCoverArtWouldBeLost)
	}
	codec, ok := encodeprofile.CodecFromFFprobeName(tech.VideoCodec)
	if !ok {
		return plan, fmt.Errorf("%w: %s", ErrUnsupportedCodec, tech.VideoCodec)
	}

	dir := filepath.Dir(src)
	var scratch scratchFiles
	defer scratch.cleanup()

	sp, err := planStreams(ctx, src, dir, r, tech.Streams, &scratch)
	if err != nil {
		return plan, err
	}
	sp.format = tech.VideoFormat
	sp.rotation = tech.Rotation
	if codec == encodeprofile.CodecH265 {
		hp, _ := sourceHEVC(ctx, src)
		sp.x265 = edgeX265Args(x265.PoolParam(ctx), hp)
	}
	plan.Notes = mediainfo.DropNote(sp.fates)
	// The same "Streams:" block an encode's log opens with.
	logSegment(opts, "Streams:")
	for _, l := range mediainfo.Lines(sp.fates) {
		logSegment(opts, "  "+l)
	}

	fixup := verifyAndRestoreRating(ctx, r, sp.want(), restoreRating)
	logSegment(opts, "smart cut plan: "+plan.Describe())
	logSegment(opts, fmt.Sprintf("smart cut: re-encoded video uses %s CRF %d (the source's own codec); audio is copied, not re-encoded",
		codec, profile.CRF))

	err = writeConcat(ctx, src, dst, dir, r, plan, codec, profile, sp, &scratch, fixup, opts)
	if errors.Is(err, ErrVerificationFailed) {
		// Refused, never retried as a whole-range encode. The known cause:
		// an MP4 'hvc1' track holds one set of HEVC parameter sets, taken
		// from the first segment, and the muxer strips the later ones'
		// in-band ones. That decodes only when the source's encoder
		// settings are compatible with the edges' x265: WPP is matched to
		// the source (edgeX265Args), other settings are not. It has worked
		// for x265 output (our Encode, HandBrake, Shotcut), not iPhone HEVC.
		// 'hev1' would keep them but Apple's players don't play it.
		err = fmt.Errorf("%w. Some sources (iPhone footage among them) use encoder settings that can't share one MP4 video track with re-encoded edges; cut on keyframes instead", err)
		logSegment(opts, "smart cut: refused — "+err.Error())
	}
	return plan, err
}

// logSegment calls opts.OnOutput with one line, if set.
func logSegment(opts WriteOptions, line string) {
	if opts.OnOutput != nil {
		opts.OnOutput(line)
	}
}

// writeConcat produces plan's head/middle/tail segments and joins them —
// see the package doc for the whole mechanism. Returns an error wrapping
// ErrVerificationFailed (never committing dst) when the assembled result
// fails Write's own decode check; Write refuses the cut.
func writeConcat(ctx context.Context, src, dst, dir string, r videocut.Range, plan Plan, codec encodeprofile.Codec, profile encodeprofile.Profile, sp streamPlan, scratch *scratchFiles, fixup func(string) error, opts WriteOptions) error {
	var segments []segment
	// headKept is false once a head turns out to hold no frame.
	headKept := plan.HeadEncode

	// Progress spans the two encodes as one: the head reports 0..head,
	// the tail head..head+tail.
	var headSec, tailSec float64
	if plan.HeadEncode {
		headSec = plan.MiddleStart - r.Start
	}
	if plan.TailEncode {
		tailSec = r.End - plan.MiddleEnd
	}
	progress := func(offset float64) func(float64) {
		if opts.OnProgress == nil {
			return nil
		}
		return func(sec float64) { opts.OnProgress(offset+sec, headSec+tailSec) }
	}

	if plan.HeadEncode {
		// The head holds whole source frames: the first one at or after the
		// requested start up to the keyframe. Its real length is the keyframe's time
		// minus that frame's, which is shorter than "keyframe minus requested start"
		// when the start falls between frames. The join is placed by this real
		// length, so the seam lands on the frame grid.
		firstFrame, found, ferr := firstFrameFrom(ctx, src, r.Start, plan.MiddleStart)
		if ferr != nil {
			// Cannot tell: fall back to the requested start (the join may then sit a
			// fraction of a frame off the grid, as it always did).
			firstFrame, found = r.Start, true
		}
		headLen := plan.MiddleStart - firstFrame
		if !found {
			// The start is less than one frame before the keyframe, so no frame of
			// the source lies between them (a window of 40 ms at 25 frames a second,
			// 80 ms at 12.5, more on a variable frame rate source). The first frame
			// at or after the start is the keyframe itself, so the cut begins there;
			// joining an empty head would fail ("Impossible to open ...head.ts").
			logSegment(opts, fmt.Sprintf("smart cut: no frame lies between the start and the keyframe at %ss; starting at the keyframe",
				videocut.FormatSeconds(plan.MiddleStart)))
			headKept = false
			r.Start = plan.MiddleStart
		} else {
			head, err := scratch.add(dir, ".tcsmartcut-*-head.ts")
			if err != nil {
				return fmt.Errorf("smartcut: creating scratch file: %w", err)
			}
			// Seek and trim from the first frame, not the requested start: from an
			// off-grid start the trim lands a fraction of a frame late and lets the
			// keyframe's own frame into the head, where it would repeat the middle's.
			args := []string{
				"-ss", videocut.FormatSeconds(firstFrame),
			}
			args = append(args, sp.decodeArgs()...)
			args = append(args,
				"-i", src,
				// Ends just before the middle's first keyframe, never on it.
				"-t", videocut.FormatSeconds(headLen-videocut.SeekBias),
			)
			args = append(args, sp.segmentMaps()...)
			args = append(args, segmentEncodeArgs(codec, profile.CRF, sp.format)...)
			args = append(args, sp.x265...)
			args = append(args, "-f", "mpegts", head)
			logSegment(opts, fmt.Sprintf("smart cut: encoding head segment (%ss)", videocut.FormatSeconds(headLen)))
			if err := runFFmpegProgress(ctx, "smart cut head", args, progress(0)); err != nil {
				return err
			}
			if n, err := videoPackets(ctx, head); err == nil && n == 0 {
				// Same as above, found only after the encode (the frame list was not
				// available, or disagreed with the encoder).
				logSegment(opts, fmt.Sprintf("smart cut: the head holds no frame; starting at the keyframe at %ss",
					videocut.FormatSeconds(plan.MiddleStart)))
				headKept = false
				r.Start = plan.MiddleStart
			} else {
				segments = append(segments, segment{head, headLen})
				// The video begins at that frame, so the audio and the final trim do too.
				r.Start = firstFrame
			}
		}
	}

	mid, err := scratch.add(dir, ".tcsmartcut-*-mid.ts")
	if err != nil {
		return fmt.Errorf("smartcut: creating scratch file: %w", err)
	}
	midLen := plan.MiddleEnd - plan.MiddleStart
	midArgs := []string{
		"-ss", videocut.CopyStart(plan.MiddleStart),
		"-i", src,
		// Only a read limit: middleFilter decides where the copy ends.
		"-t", videocut.FormatSeconds(midLen + copyReadMargin),
	}
	midArgs = append(midArgs, sp.segmentMaps()...)
	midArgs = append(midArgs,
		"-c", "copy",
		"-bsf:v", middleFilter(midLen)+","+annexbFilter(codec),
		"-f", "mpegts", mid,
	)
	logSegment(opts, fmt.Sprintf("smart cut: copying middle segment (%ss)", videocut.FormatSeconds(plan.MiddleEnd-plan.MiddleStart)))
	if err := runFFmpeg(ctx, "smart cut middle", midArgs); err != nil {
		return err
	}
	if headKept && codec == encodeprofile.CodecH265 {
		// The middle's first keyframe follows a re-encoded head: mark it
		// a broken link so it may start a new sequence (markBrokenLink).
		if err := markBrokenLink(mid); err != nil {
			return err
		}
	}
	segments = append(segments, segment{mid, midLen})

	if plan.TailEncode {
		tail, err := scratch.add(dir, ".tcsmartcut-*-tail.ts")
		if err != nil {
			return fmt.Errorf("smartcut: creating scratch file: %w", err)
		}
		args := []string{
			// Starts just before its keyframe so the accurate seek keeps it.
			"-ss", videocut.FormatSeconds(plan.MiddleEnd - videocut.SeekBias),
		}
		args = append(args, sp.decodeArgs()...)
		args = append(args,
			"-i", src,
			// Measured from MiddleEnd-SeekBias, so this ends at End-SeekBias:
			// the frame at End itself is outside the range.
			"-t", videocut.FormatSeconds(r.End-plan.MiddleEnd),
		)
		args = append(args, sp.segmentMaps()...)
		args = append(args, segmentEncodeArgs(codec, profile.CRF, sp.format)...)
		args = append(args, sp.x265...)
		args = append(args, "-f", "mpegts", tail)
		logSegment(opts, fmt.Sprintf("smart cut: encoding tail segment (%ss)", videocut.FormatSeconds(r.End-plan.MiddleEnd)))
		if err := runFFmpegProgress(ctx, "smart cut tail", args, progress(headSec)); err != nil {
			return err
		}
		segments = append(segments, segment{tail, r.End - plan.MiddleEnd})
	}

	list, err := scratch.add(dir, ".tcsmartcut-*-list.txt")
	if err != nil {
		return fmt.Errorf("smartcut: creating scratch file: %w", err)
	}
	if err := writeConcatList(list, segments); err != nil {
		return fmt.Errorf("smartcut: writing concat list: %w", err)
	}

	joined, err := scratch.add(dir, ".tcsmartcut-*-join.ts")
	if err != nil {
		return fmt.Errorf("smartcut: creating scratch file: %w", err)
	}
	logSegment(opts, "smart cut: joining segments")
	if err := runFFmpeg(ctx, "smart cut join", []string{
		"-f", "concat", "-safe", "0", "-i", list, "-map", "0", "-c", "copy", "-f", "mpegts", joined,
	}); err != nil {
		return err
	}

	// The final remux takes the video from the joined TS (input 1) and
	// everything else from src (input 0), seeked to r.Start: metadata, the
	// cover, and every kept audio track, copied once for the whole range.
	// Audio has no keyframes, so it never needs re-encoding or splicing;
	// joining it in the segments re-encoded its edges and let its timing
	// pull the video's around at each seam. Subtitles come from their
	// re-timed SRT inputs (2 onward). src is also Spec.Src, which is what
	// fsattr.PreserveTo carries this result's filesystem attributes from.
	// -map_chapters -1 mirrors videocut.Args: a trim shifts the timeline
	// under a chapter's stored offset. "-t" trims the copied audio to the
	// range; the video already ends there.
	finalArgs := append([]string{"-map", "1:v:0"}, sp.audioMaps()...)
	finalArgs = append(finalArgs, sp.extraMaps(2)...)
	finalArgs = append(finalArgs,
		"-t", videocut.FormatSeconds(r.End-r.Start),
		"-map_metadata", "0", "-map_chapters", "-1",
		"-c", "copy",
	)
	if codec == encodeprofile.CodecH265 {
		// Only meaningful now, at the real MP4/MOV muxer — see
		// segmentEncodeArgs' own doc comment for why the TS intermediates
		// never carry this.
		finalArgs = append(finalArgs, "-tag:v", "hvc1")
	}
	finalArgs = append(finalArgs, sp.outputArgs()...)
	finalArgs = append(finalArgs, "-movflags", "+faststart")

	logSegment(opts, "smart cut: finalizing")
	err = remux.Run(ctx, remux.Spec{
		Src: src, Dst: dst, Label: "smart cut", Prefix: "tcsmartcut",
		SrcArgs: []string{"-ss", videocut.FormatSeconds(r.Start)},
		Inputs:  append([]string{joined}, sp.subInputs()...),
		// MPEG-TS cannot carry a display rotation, so the joined video has lost it
		// and gets it back here.
		InputOpts: [][]string{sp.rotationArgs()},
		Args:      finalArgs,
		Fixup:     fixup,
		OnOutput:  opts.OnOutput,
	})
	return err
}

// videoPackets counts the video packets in a finished segment, 0 when it holds
// none (an encode of a stretch with no frame in it writes an empty file).
func videoPackets(ctx context.Context, path string) (int, error) {
	// ffmpeg leaves a zero-byte file when nothing was encoded, which ffprobe
	// cannot open at all.
	if fi, err := os.Stat(path); err == nil && fi.Size() == 0 {
		return 0, nil
	}
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts", "-of", "csv=p=0", path).Output()
	if err != nil {
		return 0, err
	}
	return len(strings.Fields(string(out))), nil
}

// firstFrameFrom is the presentation time of the first video frame of src at or
// after start and before end, found from the packet headers. found is false when
// there is none: no frame lies in the stretch. A window read starts at the
// keyframe before start, so its earlier packets are filtered out here.
func firstFrameFrom(ctx context.Context, src string, start, end float64) (t float64, found bool, err error) {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts_time", "-of", "csv=p=0",
		"-read_intervals", strconv.FormatFloat(start, 'f', 6, 64)+"%"+strconv.FormatFloat(end, 'f', 6, 64), src).Output()
	if err != nil {
		return 0, false, err
	}
	const eps = 1e-4 // pts_time is printed to 6 places
	best := math.Inf(1)
	for _, f := range strings.Fields(string(out)) {
		v, perr := strconv.ParseFloat(strings.Trim(f, ","), 64)
		if perr != nil {
			continue
		}
		if v >= start-eps && v < end-eps && v < best {
			best = v
		}
	}
	if math.IsInf(best, 1) {
		return 0, false, nil
	}
	return best, true, nil
}
