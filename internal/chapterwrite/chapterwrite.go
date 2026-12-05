// Package chapterwrite writes chapter marks into MP4-container video
// files by remuxing with ffmpeg.
//
// It is the write-side counterpart to internal/mediainfo's chapter reads.
// Unlike descriptive tags (moov.udta.meta.ilst atoms, edited in place by
// internal/tagwrite / kid3-cli), MP4 chapters are a separate chapter
// track that TagLib cannot author — so the only reliable path is an
// ffmpeg stream-copy remux to a new file, then an atomic rename over the
// original. The remux is I/O-bound (no re-encode) but does copy the whole
// file, so it is heavier than an in-place tag edit.
//
// Three subtleties the remux must handle (verified empirically):
//   - ffmpeg's mov muxer drops the 'rate' star-rating atom, so a rating
//     that lived in a tag is re-applied afterwards via internal/tagwrite.
//   - `-map 0` preserves every stream — cover art included — on every
//     container this package accepts except .mov: its "mov" muxer flavor
//     silently drops any attached_pic stream no matter how it is mapped
//     (this was claimed fixed by `-map 0` alone; it wasn't — see
//     ErrCoverArtWouldBeLost and Write's .mov guard). `-map -0:d` drops
//     the old chapter/data track so replacing chapters does not
//     duplicate it. MP4 anchors the first chapter at 0:00.
//   - remux.MuxFormat muxes anything that isn't .mov as MP4 regardless of
//     its actual extension, so an unsupported container (.mkv, .avi, …)
//     must be refused rather than silently rewritten as MP4 under its own
//     filename — see Supported and ErrUnsupportedContainer.
package chapterwrite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// Chapter is one chapter mark: a start offset in seconds and an optional
// title. Ends are derived on write (chapters partition the timeline), so
// they are not carried here.
type Chapter struct {
	Start float64
	Title string
}

// chapterTimebase is the ffmetadata TIMEBASE denominator: START/END are
// written in milliseconds (1/1000 s).
const chapterTimebase = 1000

// mp4Exts are the containers this package may rewrite.
//
// ⚠️ Deliberately the same set as internal/subwrite's copy — unlike
// internal/thumbembed's narrower one, this includes .mov: chapters are
// their own track, not an attached_pic stream, so a chapter edit on a
// .mov remuxes cleanly. It is only cover art the "mov" muxer flavor
// cannot carry through, which Write guards separately (see
// ErrCoverArtWouldBeLost) rather than by excluding the container.
// internal/scan/mp4exts_shared_test.go's TestMP4ExtsMatchSubwrite asserts
// this copy agrees with subwrite's, so a divergence is a build failure
// rather than a silent bug.
var mp4Exts = map[string]bool{
	".m4a": true, ".m4b": true, ".m4v": true, ".mov": true, ".mp4": true,
}

// ErrUnsupportedContainer reports a container remux.MuxFormat cannot mux
// as itself: every extension but .mov is muxed as "mp4" regardless of
// what it actually is, so handing this an .mkv (or any other container
// outside mp4Exts) silently produced an MP4 carrying that filename, with
// no error anywhere — verified: format_name went matroska,webm ->
// mov,mp4,m4a,3gp,3g2,mj2 while the name on disk never changed. Same
// shape as internal/subwrite.ErrUnsupportedContainer and
// internal/thumbembed.ErrUnsupportedContainer: an allow-list rather than
// a deny-list, so an unknown container fails closed instead of being
// quietly rewritten.
var ErrUnsupportedContainer = errors.New("chapterwrite: only MP4-family files can carry chapters")

// ErrCoverArtWouldBeLost reports a .mov file that already carries
// embedded cover art (an attached_pic stream) a chapter edit cannot
// preserve: ffmpeg's "mov" muxer flavor silently drops any attached_pic
// stream on any remux, no matter how it is mapped — the same limitation
// internal/thumbembed found first and excludes .mov entirely for (see
// TC-0108). Switching this
// package to the "mp4" flavor for .mov is not the fix: it can carry
// attached_pic, but refuses outright on the Apple-only opaque companion
// tracks (spatial audio, HDR metadata) a real iPhone .mov commonly
// carries alongside its cover — tracks `-map 0` otherwise keeps.
//
// So, unlike thumbembed, chapterwrite does not exclude .mov outright —
// chapters alone remux cleanly on it — but refuses the one case that
// would actually destroy something: a .mov that already has a cover.
// Refusing rather than silently dropping the cover or attempting a
// re-embed that would hit the identical muxer limitation right back.
var ErrCoverArtWouldBeLost = errors.New("chapterwrite: this .mov file has embedded cover art that a chapter edit would destroy")

// Supported reports whether path is a container Write may rewrite.
func Supported(path string) bool {
	return mp4Exts[strings.ToLower(filepath.Ext(path))]
}

// Available reports whether ffmpeg can be found on PATH.
func Available() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// buildFFMetadata renders an ffmetadata document describing chapters.
// Chapters are assumed sorted by Start. Ends are contiguous — each
// chapter runs until the next one starts, and the last runs until
// duration. An empty list yields just the header (which clears all
// chapters on remux).
func buildFFMetadata(chapters []Chapter, duration float64) string {
	var b strings.Builder
	b.WriteString(";FFMETADATA1\n")
	for i, c := range chapters {
		end := duration
		if i+1 < len(chapters) {
			end = chapters[i+1].Start
		}
		startMS := int64(c.Start * chapterTimebase)
		endMS := int64(end * chapterTimebase)
		if endMS < startMS {
			endMS = startMS
		}
		b.WriteString("[CHAPTER]\n")
		fmt.Fprintf(&b, "TIMEBASE=1/%d\n", chapterTimebase)
		fmt.Fprintf(&b, "START=%d\n", startMS)
		fmt.Fprintf(&b, "END=%d\n", endMS)
		// ffmetadata escapes =, ;, #, \ and newline with a backslash.
		//
		// ⚠️ The line is written even when the title is empty. Left out,
		// ffmpeg's MP4 muxer fills the chapter in from a *neighbouring*
		// one: [0:00 untitled, 5s "Second"] came back as two chapters
		// both titled "Second", with the first one's end moved to 15s
		// (measured, ffmpeg 8). An explicit empty title round-trips as
		// an empty title and the right bounds.
		fmt.Fprintf(&b, "title=%s\n", escapeMeta(c.Title))
	}
	return b.String()
}

// escapeMeta escapes the ffmetadata special characters so a title with
// '=', ';', '#', '\' or a newline round-trips.
func escapeMeta(s string) string {
	r := strings.NewReplacer(
		`\`, `\\`,
		"=", `\=`,
		";", `\;`,
		"#", `\#`,
		"\n", `\n`,
	)
	return r.Replace(s)
}

// Write replaces the chapters in the file at path with the given list
// (an empty list clears them). It remuxes with ffmpeg (stream copy) to a
// temp file in the same directory, re-applies restoreRating (when > 0)
// so a tag rating survives ffmpeg dropping the 'rate' atom, then renames
// the temp file over the original. The original is left untouched unless
// the whole operation succeeds.
func Write(path string, chapters []Chapter, duration float64, restoreRating *int) error {
	if !Supported(path) {
		return fmt.Errorf("%w: %s — convert it to .mp4 first (tidecomb convert)",
			ErrUnsupportedContainer, filepath.Ext(path))
	}
	// .mov's own muxer flavor cannot carry attached_pic through a remux
	// (see ErrCoverArtWouldBeLost), so a file that already has a cover
	// must be refused before anything is touched, not discovered after.
	if strings.ToLower(filepath.Ext(path)) == ".mov" {
		tech, err := mediainfo.Probe(path)
		if err != nil {
			return fmt.Errorf("chapterwrite: probing for cover art before remux: %w", err)
		}
		if tech.CoverStreamIndex != nil {
			return fmt.Errorf("%w — convert it to .mp4 first (tidecomb convert)", ErrCoverArtWouldBeLost)
		}
	}

	meta, err := os.CreateTemp(filepath.Dir(path), ".chapmeta-*.txt")
	if err != nil {
		return err
	}
	defer os.Remove(meta.Name())
	if _, err := meta.WriteString(buildFFMetadata(chapters, duration)); err != nil {
		meta.Close()
		return err
	}
	if err := meta.Close(); err != nil {
		return err
	}

	return remux.Run(context.Background(), remux.Spec{
		Src:    path,
		Label:  "chapter",
		Prefix: "chapout",
		Inputs: []string{meta.Name()},
		// -map 0 keeps every stream — cover art included on every
		// container reaching this point, since a .mov that has one was
		// already refused above; -map -0:d drops the old chapter/data
		// track; -map_chapters 1 takes chapters from the meta file; -c
		// copy avoids re-encoding. -movflags +faststart relocates the moov
		// atom to the front so the browser can seek/play over HTTP range
		// requests — without it ffmpeg leaves moov after mdat and playback
		// errors on seek.
		Args: []string{
			"-map", "0", "-map", "-0:d",
			"-map_metadata", "0", "-map_chapters", "1",
			"-c", "copy",
			"-movflags", "+faststart",
		},
		// ffmpeg's mov muxer omits the 'rate' atom, so re-apply a tag rating.
		Fixup: func(tmp string) error {
			if restoreRating == nil || *restoreRating <= 0 {
				return nil
			}
			if err := tagwrite.Write(tmp, tagwrite.Fields{Rating: restoreRating}); err != nil {
				return fmt.Errorf("restoring rating after remux: %w", err)
			}
			return nil
		},
	})
}
