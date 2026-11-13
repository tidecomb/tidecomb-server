package scan

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/convert"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// MovConvertOutcome is one file's result from ConvertMovFile.
type MovConvertOutcome struct {
	ID   string
	Path string // the file's library-relative path, for display
	// Status is "converted", "skipped" (not a .mov/.mkv, or a .mp4 sibling
	// already exists — not an error), "refused" (convert.PlanLossless
	// declined, e.g. video/audio that would need a re-encode), or
	// "failed" (the remux itself errored).
	Status string
	Reason string // populated for every status except "converted"
}

// ConvertMovFile remuxes one video file from .mov or .mkv (see
// convert.LosslessSource) to .mp4 in place: video
// and audio stream-copied, never re-encoded — convert.PlanLossless refuses
// rather than degrading the picture or silently re-encoding audio, which
// is the entire reason this exists as its own action rather than reusing
// ConvertContainers' policy. Tags and capture location are carried across
// (-map_metadata 0, locationArgs), and the star rating is restored
// afterwards, because ffmpeg's mov/mp4 muxer drops the 'rate' atom on any
// remux — the same trap internal/chapterwrite and ConvertContainers
// already work around.
//
// The record id is preserved exactly as ConvertContainers/
// reindexConverted already do it: collection membership must survive a
// container change untouched, which is the whole reason this package
// takes a *db.Store rather than just rewriting bytes on disk.
//
// Deliberately id-driven rather than ConvertContainers' directory walk:
// this is the per-file entry point a selector-scoped HTTP bulk action
// (internal/server/movconvert.go) calls once per planned file, matching
// RefreshFile's shape rather than ConvertContainers'. It never returns an
// error for an ordinary "this file isn't eligible" outcome — only for
// something the caller could not have predicted from the selector alone
// (the id no longer resolves) — so a bulk pass over many files can report
// every one of them without a single bad id aborting the rest.
func ConvertMovFile(ctx context.Context, s *db.Store, lib config.Library, id string) (MovConvertOutcome, error) {
	rel, _, _, err := s.FileIdentity(ctx, id)
	if err != nil {
		return MovConvertOutcome{}, fmt.Errorf("loading file %s: %w", id, err)
	}
	out := MovConvertOutcome{ID: id, Path: rel}

	if !convert.LosslessSource(rel) {
		out.Status, out.Reason = "skipped", "not a .mov or .mkv file"
		return out, nil
	}

	src := filepath.Join(lib.Path, filepath.FromSlash(rel))
	dst := strings.TrimSuffix(src, filepath.Ext(src)) + ".mp4"
	if _, err := os.Stat(dst); err == nil {
		out.Status, out.Reason = "skipped", filepath.Base(dst)+" already exists"
		return out, nil
	}

	tech, err := mediainfo.Probe(src)
	if err != nil {
		out.Status, out.Reason = "failed", "probe: "+err.Error()
		return out, nil
	}
	plan := convert.PlanLossless(tech.VideoCodec, tech.AudioCodec).
		WithSubtitles(mediainfo.SubtitleCodecs(tech.Subtitles)).
		WithAudioStreams(tech.AudioCodecs)
	if !plan.OK() {
		out.Status, out.Reason = "refused", plan.Refusal
		return out, nil
	}

	// convert.Quality only ever matters for an audio re-encode, which
	// PlanLossless never plans — passed through only because Plan.Args
	// takes one; its value is inert here.
	args := append(plan.Args(convert.QualityMedium), locationArgs(tech)...)
	if err := remux.Run(ctx, remux.Spec{
		Src: src, Dst: dst, Label: "mov-convert", Prefix: "movconvert",
		Args: args, Fixup: restoreRating(src),
	}); err != nil {
		out.Status, out.Reason = "failed", err.Error()
		return out, nil
	}

	// The .mp4 is good from here on; a problem retiring the original or
	// updating the index is reported but does not undo the conversion —
	// same reasoning as ConvertContainers' identical two warnings. Always
	// trashed, never hard-deleted: trash.Retire is the exact convenience
	// wrapper the server's own delete handler calls (internal/server/
	// delete.go), landing in the library's default ".tc-trash" — this is
	// a web-triggered action with no --trash-dir flag to opt out with.
	out.Status = "converted"
	out.Reason = plan.Notes(tech.Streams, tech.AudioCodec)
	if _, err := trash.Retire(lib.Path, src); err != nil {
		warn := "converted, but could not retire the original: " + err.Error()
		if out.Reason != "" {
			out.Reason += "; " + warn
		} else {
			out.Reason = warn
		}
	}
	if err := reindexConverted(ctx, s, lib, rel, dst); err != nil {
		warning := "index update failed: " + err.Error()
		if out.Reason != "" {
			out.Reason += "; " + warning
		} else {
			out.Reason = warning
		}
	}
	return out, nil
}
