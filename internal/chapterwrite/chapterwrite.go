// Package chapterwrite writes chapter marks into MP4-container video
// files.
//
// It is the write-side counterpart to internal/mediainfo's chapter reads.
// Unlike descriptive tags (moov.udta.meta.ilst atoms, edited in place by
// internal/tagwrite / kid3-cli), MP4 chapters are a separate chapter
// track that TagLib cannot author. So ffmpeg writes that track, alone, and it is
// joined to a copy of the original (remux.Spec.Tracks), which then replaces it.
// Every other track and tag stays as it is: covers, a camera's telemetry and the
// pictures of the chapters included. Nothing is re-encoded, but the whole file is
// copied, so it is heavier than an in-place tag edit.
//
// Two subtleties (verified empirically):
//   - MP4 anchors the first chapter at 0:00.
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

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/remux"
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
// ⚠️ Deliberately the same set as internal/subwrite's copy.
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
// (an empty list clears them). The original is left untouched unless the
// whole operation succeeds.
func Write(path string, chapters []Chapter, duration float64) error {
	if !Supported(path) {
		return fmt.Errorf("%w: %s — convert it to .mp4 first (tidecomb convert)",
			ErrUnsupportedContainer, filepath.Ext(path))
	}
	spec := remux.Spec{
		Src:    path,
		Label:  "chapter",
		Prefix: "chapout",
		Tracks: func(string) (mp4tags.TrackEdit, error) { return mp4tags.TrackEdit{Chapters: true}, nil },
	}
	if len(chapters) == 0 {
		return remux.Run(context.Background(), spec)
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
	// ffmpeg writes chapters only beside another track, so it gets a moment of
	// silence, which is not kept.
	spec.Inputs = []string{"anullsrc=d=0.1", meta.Name()}
	spec.InputOpts = [][]string{{"-f", "lavfi"}}
	spec.Args = []string{"-map", "0", "-map_chapters", "1", "-c:a", "aac"}
	return remux.Run(context.Background(), spec)
}
