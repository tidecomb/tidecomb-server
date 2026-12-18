package audiocut

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// Range is the part of the file to keep, in seconds. It is videocut's, so a
// caller validates it the same way.
type Range = videocut.Range

// ErrUnsupportedFormat reports a file whose extension is not in Supported.
var ErrUnsupportedFormat = errors.New("audiocut: this audio format cannot be cut losslessly yet")

// ErrHasChapters reports a file with chapter marks, which a trim would destroy.
var ErrHasChapters = errors.New("audiocut: this file has chapters, which a trim would drop")

// preroll is how far before the start the copy begins, in seconds: more than
// one frame of any AAC profile (HE-AAC's is 2048 samples, 43 ms at 48 kHz), so a
// whole frame is always available to prime the decoder. See the package comment.
const preroll = 0.1

// formats are the extensions Write cuts. Each is added with its own measured
// test (package comment), never on the strength of "ffmpeg can copy it".
var formats = map[string]bool{".m4a": true}

// Supported reports whether path has an extension Write cuts.
func Supported(path string) bool {
	return formats[strings.ToLower(filepath.Ext(path))]
}

// Available reports whether the tool Write needs is installed.
func Available() bool { return videocut.Available() }

// SrcArgs are the input-side arguments for r: seek [preroll] early, then shift
// timestamps so the requested start is time zero. A start inside the first
// [preroll] seconds seeks to the beginning and shifts by whatever is there, and
// a start of zero adds nothing (the source's own priming already applies).
func SrcArgs(r Range) []string {
	if r.Start <= 0 {
		return nil
	}
	seek := r.Start - preroll
	if seek < 0 {
		seek = 0
	}
	return []string{
		"-ss", videocut.FormatSeconds(seek),
		"-itsoffset", videocut.FormatSeconds(-(r.Start - seek)),
	}
}

// Args are the output-side arguments for r: the kept length, every stream but
// data (so cover art travels), tags kept, chapters not (Write refuses a file
// that has any), a plain copy.
func Args(r Range) []string {
	return []string{
		"-t", videocut.FormatSeconds(r.End - r.Start),
		"-map", "0", "-map", "-0:d",
		"-map_metadata", "0",
		"-map_chapters", "-1",
		"-c", "copy",
		"-movflags", "+faststart",
	}
}

// Note is the line a finished cut reports: where it landed, since a stream copy
// cannot end between frames.
const Note = "Lossless: the start is exact; the end falls on the next audio frame boundary, up to a few tens of milliseconds late."

// Write copies the part of src described by r to dst. restoreRating, when
// positive, is written back afterwards because ffmpeg's mov muxer drops the
// rating atom (the same reason videocut.Write takes it).
func Write(ctx context.Context, src, dst string, r Range, restoreRating *int) error {
	began := time.Now()
	if !Supported(src) {
		return fmt.Errorf("%w: %s", ErrUnsupportedFormat, filepath.Ext(src))
	}
	tech, err := mediainfo.Probe(src)
	if err != nil {
		return fmt.Errorf("audiocut: probing before the cut: %w", err)
	}
	if len(tech.Chapters) > 0 {
		return fmt.Errorf("%w (%d of them)", ErrHasChapters, len(tech.Chapters))
	}

	err = remux.Run(ctx, remux.Spec{
		Src:     src,
		Dst:     dst,
		Label:   "cut",
		Prefix:  "tccut",
		SrcArgs: SrcArgs(r),
		Args:    Args(r),
		Fixup: func(tmp string) error {
			if restoreRating == nil || *restoreRating <= 0 {
				return nil
			}
			if werr := tagwrite.Write(tmp, tagwrite.Fields{Rating: restoreRating}); werr != nil {
				return fmt.Errorf("restoring rating after cut: %w", werr)
			}
			return nil
		},
	})
	if err != nil {
		slog.Error("audio cut remux", "path", src, "elapsed", time.Since(began), "err", err)
		return err
	}
	slog.Info("audio cut remux", "path", src, "elapsed", time.Since(began))
	return nil
}
