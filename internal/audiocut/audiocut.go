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
var formats = map[string]method{
	".m4a":  copyAAC,
	".mp3":  cutMP3,
	".flac": reencode,
	".wav":  reencode,
}

// method is how a format is cut: a stream copy with a priming frame (AAC), the
// frame-level mp3 cutter (mp3.go), or a re-encode to the same lossless codec.
type method int

const (
	copyAAC method = iota + 1
	cutMP3
	reencode
)

// Supported reports whether path has an extension Write cuts.
func Supported(path string) bool {
	return formats[strings.ToLower(filepath.Ext(path))] != 0
}

// Refusal is the message for an audio file Write will not cut, naming the
// reason where there is a specific one; "" when the format is supported.
func Refusal(path string) string {
	switch ext := strings.ToLower(filepath.Ext(path)); ext {
	case ".opus", ".ogg", ".oga", ".spx":
		return "Ogg files (Opus, Vorbis) cannot be cut losslessly: a stream copy gets the start's preroll wrong and drops the tags"
	default:
		if formats[ext] != 0 {
			return ""
		}
		return "this audio format cannot be cut losslessly (supported: .m4a, .mp3, .flac, .wav)"
	}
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

// ReencodeSrcArgs and ReencodeArgs are for FLAC and WAV (TC-0249 stage 3). A
// stream copy of either is not exact: measured, a FLAC cut begins up to a whole
// frame early (122 samples here, up to 4096) and keeps the source's length and
// MD5 in STREAMINFO, and a WAV cut ends on a 1024-sample packet. Decoding and
// encoding the same lossless codec again is bit-exact PCM, sample-accurate at
// both ends, with correct headers (STREAMINFO, the RIFF and data sizes).
func ReencodeSrcArgs(r Range) []string {
	return []string{"-ss", videocut.FormatSeconds(r.Start)}
}

// ReencodeArgs keeps every stream but data (FLAC's cover travels as a picture
// block), tags kept, chapters not, the cover copied and the audio encoded as
// codec ("flac", "pcm_s16le", ...).
func ReencodeArgs(r Range, codec string) []string {
	return []string{
		"-t", videocut.FormatSeconds(r.End - r.Start),
		"-map", "0", "-map", "-0:d",
		"-map_metadata", "0",
		"-map_chapters", "-1",
		"-c:v", "copy",
		"-c:a", codec,
	}
}

// noteFrames is what a finished cut of m4a or mp3 reports: where it landed,
// since a stream copy cannot end between frames.
const noteFrames = "Lossless: the start is exact; the end falls on the next audio frame boundary, up to a few tens of milliseconds late."

// noteExact is for the formats that are cut to the sample.
const noteExact = "Lossless: cut to the sample. FLAC and WAV are re-encoded to the same codec, so the audio is bit-for-bit what the marks enclose."

// Note is the line a finished cut of path reports.
func Note(path string) string {
	if formats[strings.ToLower(filepath.Ext(path))] == reencode {
		return noteExact
	}
	return noteFrames
}

// Write copies the part of src described by r to dst. restoreRating, when
// positive, is written back afterwards because ffmpeg's mov muxer drops the
// rating atom (the same reason videocut.Write takes it).
func Write(ctx context.Context, src, dst string, r Range, restoreRating *int) error {
	began := time.Now()
	m := formats[strings.ToLower(filepath.Ext(src))]
	if m == 0 {
		return fmt.Errorf("%w: %s", ErrUnsupportedFormat, filepath.Ext(src))
	}
	tech, err := mediainfo.Probe(src)
	if err != nil {
		return fmt.Errorf("audiocut: probing before the cut: %w", err)
	}
	if len(tech.Chapters) > 0 {
		return fmt.Errorf("%w (%d of them)", ErrHasChapters, len(tech.Chapters))
	}

	if m == cutMP3 {
		// The ID3v2 tag, rating included, is copied as it is: nothing to restore.
		err = writeMP3(src, dst, r)
		if err != nil {
			slog.Error("audio cut", "path", src, "elapsed", time.Since(began), "err", err)
			return err
		}
		slog.Info("audio cut", "path", src, "elapsed", time.Since(began))
		return nil
	}
	srcArgs, args, format := SrcArgs(r), Args(r), ""
	if m == reencode {
		// remux.MuxFormat only knows the MP4 family, so name the muxer.
		format = strings.TrimPrefix(strings.ToLower(filepath.Ext(src)), ".")
		codec := "flac"
		if strings.EqualFold(filepath.Ext(src), ".wav") {
			if codec = tech.AudioCodec; !strings.HasPrefix(codec, "pcm_") {
				return fmt.Errorf("%w: WAV holding %q (only PCM)", ErrUnsupportedFormat, codec)
			}
		}
		srcArgs, args = ReencodeSrcArgs(r), ReencodeArgs(r, codec)
	}
	err = remux.Run(ctx, remux.Spec{
		Src:     src,
		Dst:     dst,
		Label:   "cut",
		Prefix:  "tccut",
		SrcArgs: srcArgs,
		Args:    args,
		Format:  format,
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
