// Package videocut performs a lossless (stream-copy) trim of a video file:
// keep [Start, End) of the source and write the result with ffmpeg's
// `-c copy`, so no frame is ever re-encoded.
//
// This is the write-side counterpart to internal/keyframes: a `-c copy`
// cut can only begin decoding cleanly on a keyframe the file already has
// (see TC-0123, finding 1),
// so Start must land on one exactly. End has no such requirement — -c copy
// simply stops copying packets at End, which never produces a corrupt
// file however it lands, unlike a cut Start would. Only Start is checked
// against a keyframe (OnKeyframe); a caller must not extend that check to
// End.
//
// Same remux shape as internal/chapterwrite, which this package is
// modelled on line for line: `-map 0 -map -0:d -map_metadata 0 -c copy
// -movflags +faststart` through internal/remux, with a rating re-applied
// afterward because ffmpeg's mov/mp4 muxer drops the 'rate' atom. Two
// differences from chapterwrite:
//   - `-map_chapters -1` drops any chapter track outright, deliberately.
//     A trim shifts the timeline underneath a chapter's stored offset, so
//     copying chapters verbatim across a cut would leave every one of
//     them pointing at the wrong moment (or past the new end) — worse
//     than having none. Not one of the item's own findings; recorded here
//     since nothing else documents the decision.
//   - No locationArgs (internal/scan/convert.go's ISO-6709 metadata
//     rewrite): that exists only because a *container* change (.mov ->
//     .mp4) loses the QuickTime-specific location atom under a plain
//     `-map_metadata 0`. A cut never changes the container, so
//     `-map_metadata 0` alone already carries it, exactly as it does for
//     chapterwrite's own in-place remux.
package videocut

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// Range is the portion of a source to keep, in seconds: [Start, End).
type Range struct {
	Start, End float64
}

// mp4Exts are the containers a cut may rewrite — the same MP4 family
// internal/chapterwrite accepts, and deliberately its own copy rather than
// a dependency on that package: internal/scan/mp4exts_shared_test.go is
// the one place that can see every copy and keeps them from drifting (see
// its own doc comment for why each writer carries one rather than sharing
// a package scan itself could depend on).
var mp4Exts = map[string]bool{
	".m4a": true, ".m4b": true, ".m4v": true, ".mov": true, ".mp4": true,
}

// ErrInvalidRange reports a cut range ValidateRange rejects: not finite,
// inverted, zero-length, or running past a known duration.
var ErrInvalidRange = errors.New("videocut: invalid cut range")

// ErrUnsupportedContainer mirrors chapterwrite.ErrUnsupportedContainer:
// remux.MuxFormat only knows how to mux "mov" or "mp4", so anything
// outside mp4Exts would silently become an MP4 wearing its old extension.
var ErrUnsupportedContainer = errors.New("videocut: only MP4-family files can be cut losslessly")

// ErrCoverArtWouldBeLost mirrors chapterwrite.ErrCoverArtWouldBeLost: a
// .mov's "mov" muxer flavor drops any attached_pic stream on any remux, no
// matter how it is mapped, so a .mov that already carries a cover must be
// refused rather than silently losing it.
var ErrCoverArtWouldBeLost = errors.New("videocut: this .mov file has embedded cover art that a lossless cut would destroy")

// keyframeTolerance is how close a Start must land to a reported keyframe
// timestamp to count as exact. Matches formatSeconds' own millisecond
// truncation, so a value this package itself renders into -ss always
// round-trips as "on the keyframe".
const keyframeTolerance = 0.001

// ValidateRange checks r against duration (0 = unknown, skips the
// end-of-file check): both bounds finite, Start non-negative, End after
// Start (rejects an inverted or zero-length range), and — when duration is
// known — End not past it. Mirrors validateThumbnailTime's shape
// (internal/server/thumbnailpick.go).
func ValidateRange(r Range, duration float64) error {
	if math.IsNaN(r.Start) || math.IsInf(r.Start, 0) || r.Start < 0 {
		return fmt.Errorf("%w: start %v is not a valid offset", ErrInvalidRange, r.Start)
	}
	if math.IsNaN(r.End) || math.IsInf(r.End, 0) {
		return fmt.Errorf("%w: end %v is not a valid offset", ErrInvalidRange, r.End)
	}
	if r.End <= r.Start {
		return fmt.Errorf("%w: end (%.3fs) must be after start (%.3fs)", ErrInvalidRange, r.End, r.Start)
	}
	if duration > 0 && r.End > duration {
		return fmt.Errorf("%w: end (%.3fs) is past the end of the file (%.3fs)", ErrInvalidRange, r.End, duration)
	}
	return nil
}

// OnKeyframe reports whether start matches one of keyframeTimes within
// keyframeTolerance. Only Start is ever checked this way — see the package
// doc for why End is exempt.
func OnKeyframe(start float64, keyframeTimes []float64) bool {
	_, ok := SnapToKeyframe(start, keyframeTimes)
	return ok
}

// SnapToKeyframe returns the keyframe start matches (within
// keyframeTolerance), and whether one does. A caller that accepted start
// as "on a keyframe" must cut at the keyframe's own indexed time, not at
// start: a client's value can sit up to a millisecond either side of it,
// and a seek that lands even slightly before a keyframe copies from the
// one before it (see SeekBias).
func SnapToKeyframe(start float64, keyframeTimes []float64) (float64, bool) {
	for _, t := range keyframeTimes {
		if math.Abs(t-start) <= keyframeTolerance {
			return t, true
		}
	}
	return 0, false
}

// formatSeconds renders t as an ffmpeg time argument, to the microsecond
// (ffprobe's own precision).
//
// ⚠️ It used to truncate to milliseconds, and that made every cut at a
// keyframe whose time isn't a whole millisecond start one keyframe early:
// a keyframe at 49.0666…s became "-ss 49.066", *before* it, so ffmpeg's
// stream copy started at the previous keyframe — 7.4s of extra frames
// hidden behind an edit list in a plain cut, and duplicated footage plus
// unresolvable references in a smart cut's copied middle
// (TC-0130, "2026-09-25"). A
// boundary argument should also be biased away from the frame it must not
// cross (SeekBias), never rendered at the frame's exact time.
func formatSeconds(t float64) string {
	return strconv.FormatFloat(math.Round(t*1e6)/1e6, 'f', 6, 64)
}

// FormatSeconds exports formatSeconds for internal/smartcut, whose
// segments seek into the same source.
func FormatSeconds(t float64) string { return formatSeconds(t) }

// Boundary arguments never sit exactly on the frame they name; each leans
// toward the side it must land on. Every boundary comes from a real packet
// timestamp, never from a frame rate, so none of this cares whether the
// frame rate is constant or variable.
const (
	// SeekBias is for boundaries ffmpeg resolves by decoding (an
	// accurate "-ss", or a "-t" end): a range that must end before frame
	// K stops at K-SeekBias, one that must start at K seeks to K-SeekBias.
	// Frames are at least 2ms apart even at 500fps, so half a millisecond
	// can never reach a neighbouring frame.
	SeekBias = 0.0005
	// copyStartBias is for a stream copy starting at keyframe K. Its
	// "-ss" must be at or just after K: before K, ffmpeg starts at the
	// keyframe before; well after K, the output's edit list starts after
	// K and hides K's own frame. 2µs clears ffprobe's ±0.5µs rounding of
	// K and stays far inside one timestamp tick (65µs at 1/15360, 11µs at
	// 1/90000), so the edit list still lands on K.
	copyStartBias = 0.000002
)

// CopyStart is the "-ss" value for a stream copy starting at keyframe k.
func CopyStart(k float64) string { return formatSeconds(k + copyStartBias) }

// SrcArgs renders r's start as an ffmpeg *input*-side argument
// (remux.Spec.SrcArgs, placed before "-i"). This must be an input option,
// not an output one: see remux.Spec.SrcArgs' own doc comment for why an
// output-side "-ss" mis-trims a -c copy cut on any source with B-frames —
// found directly while building this package, on both a synthetic fixture
// and a real iPhone .mov.
//
// Start is a keyframe (the caller snapped it, SnapToKeyframe), rendered
// by CopyStart.
func (r Range) SrcArgs() []string {
	return []string{"-ss", CopyStart(r.Start)}
}

// Args renders r's end as ffmpeg output-side arguments for a lossless
// remux, paired with SrcArgs. It uses "-t" (duration from the seek point),
// not "-to": with an input-side "-ss" already applied, "-to" is measured
// from the *rebased* (near-zero) output timeline rather than the source's
// original one, so it silently keeps far more than requested — also found
// directly while building this package. "-t" has no such trap, at the
// small, accepted cost the package doc already names: End is never
// required to be frame-exact, and a duration this rarely over-runs it by
// up to one frame, exactly like an ordinary -c copy trim's end anywhere
// else.
//
// See the package doc for why this omits -map_chapters (present, but -1:
// drop chapters outright) and any location-preserving metadata rewrite.
func (r Range) Args() []string {
	return []string{
		"-t", formatSeconds(r.End - r.Start),
		"-map", "0", "-map", "-0:d",
		"-map_metadata", "0",
		"-map_chapters", "-1",
		"-c", "copy",
		"-movflags", "+faststart",
	}
}

// Supported reports whether path is a container Write may rewrite.
func Supported(path string) bool {
	return mp4Exts[strings.ToLower(filepath.Ext(path))]
}

// Available reports whether ffmpeg can be found on PATH.
func Available() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// Write cuts r out of src and writes the result to dst (which may equal
// src for a destructive in-place overwrite; callers that need the
// original preserved must pass a different dst and handle placing it
// themselves — see internal/scan.CutFile). restoreRating, when > 0, is
// re-applied after the remux because ffmpeg's mov/mp4 muxer drops the
// 'rate' atom.
//
// The original is left untouched unless the whole operation succeeds
// (remux.Run's own guarantee): a refused container or cover-art check
// fails before anything runs, and a failed ffmpeg pass or Fixup never
// reaches dst.
func Write(ctx context.Context, src, dst string, r Range, restoreRating *int) error {
	start := time.Now()
	var srcSize int64
	if info, err := os.Stat(src); err == nil {
		srcSize = info.Size()
	}

	if !Supported(src) {
		return fmt.Errorf("%w: %s — convert it to .mp4 first (tidecomb convert)",
			ErrUnsupportedContainer, filepath.Ext(src))
	}
	// See ErrCoverArtWouldBeLost: only .mov's own muxer flavor has this
	// limitation, so only .mov needs the extra probe.
	if strings.ToLower(filepath.Ext(src)) == ".mov" {
		tech, err := mediainfo.Probe(src)
		if err != nil {
			return fmt.Errorf("videocut: probing for cover art before remux: %w", err)
		}
		if tech.CoverStreamIndex != nil {
			return fmt.Errorf("%w — convert it to .mp4 first (tidecomb convert)", ErrCoverArtWouldBeLost)
		}
	}

	// ratingElapsed is measured inside the Fixup closure and read after
	// Run returns — the closure runs synchronously inside Run, so there is
	// no race. Zero when the source carries no rating (the common "was
	// this slow because of storage or because of the always-unpadded
	// rating-restore write" question — see
	// [[real-library-layout-for-verification]] — needs both numbers, not
	// just a total).
	var ratingElapsed time.Duration
	err := remux.Run(ctx, remux.Spec{
		Src:     src,
		Dst:     dst,
		Label:   "cut",
		Prefix:  "mmcut",
		SrcArgs: r.SrcArgs(),
		Args:    r.Args(),
		// ffmpeg's mov/mp4 muxer omits the 'rate' atom, so re-apply a tag
		// rating — identical to chapterwrite.Write's own Fixup.
		Fixup: func(tmp string) error {
			if restoreRating == nil || *restoreRating <= 0 {
				return nil
			}
			fixupStart := time.Now()
			werr := tagwrite.Write(tmp, tagwrite.Fields{Rating: restoreRating})
			ratingElapsed = time.Since(fixupStart)
			if werr != nil {
				return fmt.Errorf("restoring rating after cut: %w", werr)
			}
			return nil
		},
	})
	total := time.Since(start)
	if err != nil {
		slog.Error("video cut remux", "path", src, "size_mb", srcSize>>20, "elapsed", total, "err", err)
		return err
	}
	// "ffmpeg_elapsed" is total minus the rating restore, which runs after
	// ffmpeg inside the same Run call — an approximation (it also folds in
	// the .mov cover-art probe and a couple of os.Stat calls) but close
	// enough to answer "which phase actually took the time" from the log
	// alone, without needing to reproduce the report.
	slog.Info("video cut remux", "path", src, "size_mb", srcSize>>20,
		"elapsed", total, "ffmpeg_elapsed", total-ratingElapsed, "rating_restore_elapsed", ratingElapsed)
	return nil
}
