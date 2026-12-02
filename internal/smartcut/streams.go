package smartcut

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/convert"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/nice"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// streamPlan is what a re-encoding smart cut does with each of the
// source's streams. It starts from convert.EncodeFates — the rule Encode
// uses: every decodable audio track and every text subtitle is kept, and
// only what no MP4 can hold (an audio track ffmpeg cannot decode, such as
// an iPhone's "apac" spatial audio, or a bitmap subtitle) is dropped and
// named — with two differences a cut needs:
//
//   - Embedded cover art is copied, not dropped. A cut keeps the file's
//     identity (Encode refuses a file with cover art instead; the plain
//     cutter carries it with "-map 0").
//   - Subtitles are re-timed here, in Go, rather than by ffmpeg. Every
//     seek form tried (input "-ss", output "-ss", both) either lost the cue
//     straddling the cut's start or shifted later cues by the wrong
//     amount, and the concat path's MPEG-TS intermediates cannot carry
//     mov_text at all. So each track's cues are read whole (subtitle
//     samples only — the mov demuxer skips the other streams' bytes),
//     clipped to the range, shifted to start at zero, and muxed back in
//     at the final step. A track with no cue inside the range is dropped
//     and named rather than written empty.
//
// It used to be "-map 0:v:0 -map 0:a:0? -sn -dn" on every pass, which
// silently lost a second audio track, every subtitle and the cover
// whenever a cut was not keyframe-aligned at both ends
// (TC-0127).
type streamPlan struct {
	fates []mediainfo.StreamFate
	audio []mediainfo.Stream // kept, in file order
	cover *mediainfo.Stream
	subs  []subTrack // kept, in file order
	// format is the source video's pixel format and colour signalling,
	// which the re-encoded head and tail must match (segmentEncodeArgs).
	format mediainfo.VideoFormat
	// rotation is the source's display rotation in degrees as ffprobe reports
	// it, 0 for none. The copied middle keeps the coded pixels, so the edges are
	// encoded from the coded pixels too (-noautorotate) and the rotation is put
	// back once, on the joined video (rotationArgs, inputRotation).
	rotation int
	// x265 is the head and tail's "-x265-params" (edgeX265Args), nil for
	// H.264.
	x265 []string
}

// subTrack is one kept subtitle track, rewritten for the cut.
type subTrack struct {
	stream mediainfo.Stream
	srt    string // scratch SRT: the track's cues inside the range, from zero
}

// planStreams decides every stream's fate for a cut of r out of src and
// writes the re-timed subtitle tracks into scratch files beside it.
func planStreams(ctx context.Context, src, dir string, r videocut.Range, streams []mediainfo.Stream, scratch *scratchFiles) (streamPlan, error) {
	var p streamPlan
	p.fates = convert.EncodeFates(streams)
	for i := range p.fates {
		f := &p.fates[i]
		switch {
		case f.Stream.Type == "video" && f.Stream.Cover:
			f.Fate = mediainfo.FateCopy
			st := f.Stream
			p.cover = &st
		case f.Stream.Type == "audio" && f.Fate != mediainfo.FateDropped:
			// Copied from the source for the whole range, never re-encoded
			// (writeConcat's final remux).
			f.Fate = mediainfo.FateCopy
			p.audio = append(p.audio, f.Stream)
		case f.Stream.Type == "subtitle" && f.Fate != mediainfo.FateDropped:
			cues, err := subtitleCues(ctx, src, f.Stream.Ordinal)
			if err != nil {
				return p, err
			}
			doc := subwrite.RenderSRT(clipCues(cues, r))
			if doc == "" {
				f.Fate, f.Why = mediainfo.FateDropped, "none of its cues fall inside the cut"
				continue
			}
			path, err := scratch.add(dir, ".tcsmartcut-*-sub.srt")
			if err != nil {
				return p, fmt.Errorf("smartcut: creating scratch file: %w", err)
			}
			if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
				return p, fmt.Errorf("smartcut: writing subtitle track: %w", err)
			}
			p.subs = append(p.subs, subTrack{stream: f.Stream, srt: path})
		}
	}
	return p, nil
}

// subtitleCues reads subtitle track ordinal out of src, with its original
// timing.
func subtitleCues(ctx context.Context, src string, ordinal int) ([]subwrite.Cue, error) {
	out, err := nice.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", src,
		"-map", fmt.Sprintf("0:s:%d", ordinal), "-c:s", "srt", "-f", "srt", "-").Output()
	if err != nil {
		return nil, fmt.Errorf("smartcut: reading subtitle track %d: %w", ordinal+1, err)
	}
	return subwrite.ParseSRT(string(out)), nil
}

// clipCues keeps the part of each cue inside r, shifted so r.Start is zero.
// A cue straddling either end is trimmed to it, not dropped: its words are
// on screen at the cut's first (or last) frame.
func clipCues(cues []subwrite.Cue, r videocut.Range) []subwrite.Cue {
	start := time.Duration(r.Start * float64(time.Second))
	end := time.Duration(r.End * float64(time.Second))
	var out []subwrite.Cue
	for _, c := range cues {
		if c.End <= start || c.Start >= end {
			continue
		}
		s, e := max(c.Start, start), min(c.End, end)
		out = append(out, subwrite.Cue{Start: s - start, End: e - start, Text: c.Text})
	}
	return out
}

// segmentMaps selects what each MPEG-TS segment carries: the main video
// only. Audio, cover art and subtitles never pass through the segments;
// the final remux adds them (audioMaps, extraMaps). An explicit map leaves
// everything else out; "-sn" must not be added anywhere, as it also blocks
// an explicitly mapped subtitle input.
func (p streamPlan) segmentMaps() []string {
	return []string{"-map", "0:v:0"}
}

// audioMaps selects every kept audio track from src (input 0), copied.
func (p streamPlan) audioMaps() []string {
	var args []string
	for _, a := range p.audio {
		args = append(args, "-map", fmt.Sprintf("0:a:%d", a.Ordinal))
	}
	return args
}

// extraMaps maps the cover (from src, input 0) and the re-timed subtitle
// tracks, which the caller has passed as the inputs after its last one
// (firstSub is the first subtitle input's index).
func (p streamPlan) extraMaps(firstSub int) []string {
	var args []string
	if p.cover != nil {
		args = append(args, "-map", fmt.Sprintf("0:v:%d", p.cover.Ordinal))
	}
	for i := range p.subs {
		args = append(args, "-map", fmt.Sprintf("%d:0", firstSub+i))
	}
	return args
}

// subInputs is the re-timed subtitle files, as remux.Spec.Inputs.
func (p streamPlan) subInputs() []string {
	out := make([]string, len(p.subs))
	for i, s := range p.subs {
		out[i] = s.srt
	}
	return out
}

// outputArgs goes after every codec option: the cover stays a copied
// attached picture (overriding a "-c:v"/"-tag:v" meant for the main
// video), subtitles become mov_text, and each audio and subtitle track
// gets its source identity back — an SRT input has none, and the concat
// path's MPEG-TS hop keeps a track's language but loses its title and
// handler (so this server's own transcript would stop being recognised
// as ours, see subwrite.HandlerName).
func (p streamPlan) outputArgs() []string {
	var args []string
	if p.cover != nil {
		args = append(args, "-c:v:1", "copy", "-tag:v:1", "0", "-disposition:v:1", "attached_pic")
	}
	for i, a := range p.audio {
		args = append(args, identityArgs("a", i, a)...)
	}
	if len(p.subs) > 0 {
		args = append(args, "-c:s", "mov_text")
	}
	for i, s := range p.subs {
		args = append(args, identityArgs("s", i, s.stream)...)
	}
	return args
}

func identityArgs(kind string, i int, st mediainfo.Stream) []string {
	var args []string
	spec := fmt.Sprintf("-metadata:s:%s:%d", kind, i)
	if st.Language != "" {
		args = append(args, spec, "language="+st.Language)
	}
	if st.Title != "" {
		args = append(args, spec, "title="+st.Title)
	}
	if st.Handler != "" {
		args = append(args, spec, "handler_name="+st.Handler)
	}
	return args
}

// want is what verify must find in the assembled result.
func (p streamPlan) want() streamCounts {
	return streamCounts{audio: len(p.audio), subtitles: len(p.subs), cover: p.cover != nil}
}

// streamCounts is the shape verify checks a result against: every kept
// stream arrived, so a mapping mistake fails the cut instead of silently
// committing a file with fewer tracks than the note says it kept.
type streamCounts struct {
	audio, subtitles int
	cover            bool
}

func countStreams(streams []mediainfo.Stream) streamCounts {
	var c streamCounts
	for _, st := range streams {
		switch {
		case st.Type == "audio":
			c.audio++
		case st.Type == "subtitle":
			c.subtitles++
		case st.Type == "video" && st.Cover:
			c.cover = true
		}
	}
	return c
}

// decodeArgs are the input options for the head and tail encodes. For a rotated
// source they turn autorotate off: the copied middle carries the coded pixels,
// and edges that were rotated upright would differ from it in size and
// orientation within one stream.
func (p streamPlan) decodeArgs() []string {
	if p.rotation%360 != 0 {
		return []string{"-noautorotate"}
	}
	return nil
}

// rotationArgs puts the source's display rotation back on the joined video.
func (p streamPlan) rotationArgs() []string {
	if p.rotation%360 != 0 {
		return []string{"-display_rotation", strconv.Itoa(p.rotation)}
	}
	return nil
}
