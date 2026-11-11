package scan

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/convert"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// ConvertResult summarizes a container-conversion pass.
type ConvertResult struct {
	Converted int // remuxed to .mp4 and the original retired
	Refused   int // video codec has no MP4 mapping (see convert.PlanFor)
	Failed    int // remux failed; the original is left in place
	Skipped   int // a .mp4 sibling already existed
	Planned   int // dry run only: would have been converted
}

// ConvertOptions configures a conversion pass.
type ConvertOptions struct {
	// Exts are the source extensions to convert, lower-case with the dot
	// (".mov", ".avi"). Nothing else is touched.
	Exts []string
	// Quality is the audio re-encode preset, used only for a stream that
	// cannot be stream-copied.
	Quality convert.Quality
	// TrashDir, when set, is where originals are moved after a successful
	// conversion instead of being deleted, making the operation reversible.
	// Relative paths are resolved against the library base.
	TrashDir string
	// DryRun reports what would happen and changes nothing on disk.
	DryRun bool
	// ProgressW receives one human-readable line per file.
	ProgressW io.Writer
}

func (o ConvertOptions) progressW() io.Writer {
	if o.ProgressW == nil {
		return io.Discard
	}
	return o.ProgressW
}

// matches reports whether a file name is in scope.
func (o ConvertOptions) matches(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	for _, e := range o.Exts {
		if ext == e {
			return true
		}
	}
	return false
}

// ConvertContainers remuxes matching files under lib's base path into the
// MP4 container: a stream copy of the picture (never a re-encode) that
// carries capture location and descriptive tags across, then retires the
// original.
//
// This is only ever a deliberate action (`tidecomb convert`), never an ingest
// step. Conversion exists for one population: files whose container has no
// usable tag model, so they can never carry a title, rating or chapter until
// they stop being that format — `.avi` above all. It is not a storage
// optimization; a container change leaves the streams byte-identical.
//
// It is deliberately not run on scan. An unattended background job is the
// wrong place to rewrite and delete a user's files: per-file refusals scroll
// past unread, and the operator learns nothing until they wonder why some
// files never converted. Automatic conversion belongs to an ingest path that
// owns the file from the start — a future upload API — not to a library
// setting applied retroactively to files already on disk.
//
// **Record ids are preserved**, and with them everything keyed by id —
// collection membership above all. That is the whole reason this takes a
// *db.Store: doing the conversion on disk and letting the next scan sort it
// out looks harmless but is not, because the path changes with the extension
// and content-signature move detection cannot match across a remux (csig
// folds in file size, which always changes). The scan would purge the old row
// and add a new one with a fresh id, and since collection_items.file_id has
// no foreign key by design, the file would silently vanish from every
// collection it belonged to.
//
// Descriptive metadata survives to exactly the extent it lives in the file:
// tags come across via -map_metadata, and the star rating is re-applied
// afterwards because ffmpeg's mp4 muxer drops the 'rate' atom (see
// restoreRating). Anything that existed only in the database is re-derived
// from the converted file like any other re-extraction — which for an .avi
// means nothing, since the format cannot store tags at all.
//
// Safety: a missing base path is a no-op, so offline libraries are never
// mutated. A file whose .mp4 sibling already exists is skipped rather than
// overwritten. A failed remux leaves the original untouched, so it still gets
// indexed, and reports the error to ProgressW.
func ConvertContainers(ctx context.Context, s *db.Store, lib config.Library, opts ConvertOptions) (*ConvertResult, error) {
	res := &ConvertResult{}
	if len(opts.Exts) == 0 {
		return res, nil
	}
	if info, err := os.Stat(lib.Path); err != nil || !info.IsDir() {
		return res, nil // offline / not mounted: never touch bytes
	}
	progressW := opts.progressW()

	trash := opts.TrashDir
	if trash != "" && !filepath.IsAbs(trash) {
		trash = filepath.Join(lib.Path, trash)
	}

	walkErr := filepath.WalkDir(lib.Path, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") && p != lib.Path {
			if entry.IsDir() {
				return filepath.SkipDir // .Trash-1000 and friends on removable media
			}
			return nil
		}
		if entry.IsDir() {
			// Never descend into the trash: retired originals are not
			// candidates for conversion, and on a second pass they would
			// otherwise be converted back into the library.
			if trash != "" && p == trash {
				return filepath.SkipDir
			}
			return nil
		}
		if !opts.matches(name) {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		convertOne(ctx, s, lib, p, trash, opts, res, progressW)
		return nil
	})
	if walkErr != nil {
		return res, fmt.Errorf("converting containers in %s: %w", lib.Path, walkErr)
	}
	return res, nil
}

// convertOne handles a single source file, recording its outcome in res.
// It never returns an error: one bad file must not abort the pass.
func convertOne(ctx context.Context, s *db.Store, lib config.Library, src, trash string,
	opts ConvertOptions, res *ConvertResult, progressW io.Writer) {

	rel := relPath(lib.Path, src)
	dst := strings.TrimSuffix(src, filepath.Ext(src)) + targetExt(src)

	if _, err := os.Stat(dst); err == nil {
		res.Skipped++
		fmt.Fprintf(progressW, "  convert: skip %s (%s already exists)\n", rel, filepath.Base(dst))
		return
	}

	// Probe once: the codecs decide the plan, and .mov additionally needs
	// its capture location carried across explicitly (see locationArgs).
	tech, err := mediainfo.Probe(src)
	if err != nil {
		res.Failed++
		fmt.Fprintf(progressW, "  convert: FAILED %s: probe: %v\n", rel, err)
		return
	}
	// The policy differs by kind: video refuses what it cannot stream-copy
	// rather than degrade the picture, while audio-only re-encodes to AAC
	// because its legacy sources have no MP4-native form (see PlanForAudio).
	var plan convert.Plan
	if kind, ok := KindForExt(src); ok && kind == config.MediaTypeAudio {
		plan = convert.PlanForAudio(tech.AudioCodec)
	} else {
		plan = convert.PlanFor(tech.VideoCodec, tech.AudioCodec).
			WithSubtitles(mediainfo.SubtitleCodecs(tech.Subtitles))
	}
	if !plan.OK() {
		res.Refused++
		fmt.Fprintf(progressW, "  convert: refused %s: %s\n", rel, plan.Refusal)
		return
	}

	// Describe the plan the way it will actually run. An audio-only source
	// has no picture to copy, so saying so would be both wrong and alarming
	// on the one path that is genuinely lossy.
	how := "copy"
	if !plan.Lossless() {
		how = fmt.Sprintf("re-encode %s audio at %s", tech.AudioCodec, opts.Quality.String())
		if plan.Video == convert.Copy {
			how = "copy video, " + how
		}
	}
	if note := plan.SubtitleNote(); note != "" {
		how += "; " + note
	}
	if opts.DryRun {
		res.Planned++
		fmt.Fprintf(progressW, "  convert: would convert %s -> %s (%s)\n", rel, filepath.Base(dst), how)
		return
	}

	args := append(plan.Args(opts.Quality), locationArgs(tech)...)
	if err := remux.Run(ctx, remux.Spec{
		Src:    src,
		Dst:    dst,
		Label:  "container",
		Prefix: "convert",
		Args:   args,
		Fixup:  restoreRating(src),
	}); err != nil {
		res.Failed++
		fmt.Fprintf(progressW, "  convert: FAILED %s: %v\n", rel, err)
		return
	}

	// Retire the original only once the replacement is on disk.
	if err := retire(src, lib.Path, trash); err != nil {
		// The .mp4 is good; we just could not move the original aside.
		// Report it — the file indexes as .mp4, and the leftover source is
		// skipped next pass because its .mp4 sibling now exists.
		fmt.Fprintf(progressW, "  convert: warning: wrote %s but could not retire %s: %v\n",
			filepath.Base(dst), rel, err)
	}

	if err := reindexConverted(ctx, s, lib, rel, dst); err != nil {
		fmt.Fprintf(progressW, "  convert: warning: converted %s but the index update failed: %v\n", rel, err)
	}

	res.Converted++
	fmt.Fprintf(progressW, "  convert: %s -> %s (%s)\n", rel, filepath.Base(dst), how)
}

// reindexConverted moves the existing record onto the new path and
// re-extracts it, so the conversion is invisible to everything that
// referenced the file by id.
//
// A file with no record is left alone: it was never indexed, so there is
// nothing to preserve and the scan that follows will add it as new.
func reindexConverted(ctx context.Context, s *db.Store, lib config.Library, oldRel, dst string) error {
	if s == nil {
		return nil
	}
	id, ok, err := s.FileIDByPath(ctx, lib.ID, oldRel)
	if err != nil || !ok {
		return err
	}
	info, err := os.Stat(dst)
	if err != nil {
		return err
	}
	newRel := relPath(lib.Path, dst)
	if err := s.MoveFile(ctx, lib.ID, id, newRel, info.Size(), info.ModTime().Unix()); err != nil {
		return err
	}
	// Must follow MoveFile: RefreshFile resolves the path from the record,
	// so refreshing first would stat the file that no longer exists — and it
	// tolerates a failed stat, so that would fail silently. It also
	// recomputes csig, which is mandatory after any rewrite of a file's
	// bytes or a later `mv` loses the record id. The integrity verdict it
	// also returns is discarded: this runs from `tidecomb convert` (CLI-only, no
	// diagnostics recorder available the way the server's scan path has
	// one), and a file that was just successfully remuxed from a readable
	// source has no real chance of reading back truncated.
	_, _, err = RefreshFile(ctx, s, lib, id)
	return err
}

// retire moves the converted original out of the library into trash, or
// deletes it when no trash directory is configured.
//
// internal/trash owns the placement: the original's path under the library
// is mirrored inside trash, and a name already taken gets a numeric suffix.
// That last part is why this delegates rather than renaming directly — a
// bare os.Rename silently clobbers, so converting a file, restoring it from
// trash by hand, and converting again destroyed the first retired original
// with no message.
func retire(src, base, trashDir string) error {
	if trashDir == "" {
		return os.Remove(src)
	}
	_, err := trash.RetireTo(trashDir, base, src)
	return err
}

// restoreRating re-applies the source's star rating to the converted file.
//
// ffmpeg's mov/mp4 muxer does not emit the 'rate' atom, so a stream copy
// silently drops the rating of any source that had one — the same trap
// internal/chapterwrite documents and works around after its own remux.
// Without this, converting a rated .mov would quietly unrate it.
//
// The value is the raw percent the atom holds, passed through unchanged so
// it round-trips exactly as the scanner will read it back. Returns nil when
// the source has no readable rating, which is every .avi (no tag model) and
// every untagged file, so no kid3 process is spawned in the common case.
func restoreRating(src string) func(string) error {
	if !tagwrite.Available() {
		return nil
	}
	raw := sourceRating(src)
	if raw == "" {
		return nil
	}
	return func(tmp string) error {
		if err := tagwrite.ApplyRaw(tmp, [][2]string{{"rating", raw}}); err != nil {
			return fmt.Errorf("restoring rating after conversion: %w", err)
		}
		return nil
	}
}

// sourceRating reads the raw star rating a source file carries, dispatched
// on its container the same way tagwrite.verify is: the native ilst parser
// for MP4, kid3 for everything else.
//
// Going through kid3 for non-MP4 is what makes this work for the legacy
// audio formats. Their ratings live in four unrelated places — ID3 POPM in
// .aac and .wav, ASF WM/SharedUserRating in .wma — and kid3 reads all of
// them, where internal/id3 covers only the first. A process per converted
// file is acceptable here because conversion already runs ffmpeg over every
// byte of that file; this must not be copied into the scan's metadata phase.
//
// An empty result means "no rating to carry", which is the common case and
// costs nothing further.
func sourceRating(src string) string {
	if mp4tags.IsContainer(src) {
		tags, err := mp4tags.ParseFile(src)
		if err != nil {
			return ""
		}
		return tags.Rating
	}
	raw, err := tagwrite.ReadRating(src)
	if err != nil {
		return "" // unreadable rating is not a reason to fail the conversion
	}
	return raw
}

// locationArgs carries a capture location across the remux. A plain
// `-c copy` drops Apple's QuickTime location key, so the ISO 6709 string is
// read from the source and written to the MP4 udta '©xyz' atom via ffmpeg's
// `location` tag. Returns nothing when the source has no location, which is
// every AVI.
func locationArgs(tech *mediainfo.Tech) []string {
	if tech == nil {
		return nil
	}
	iso := tech.Tags["location"]
	if iso == "" {
		iso = tech.Tags["com.apple.quicktime.location.iso6709"]
	}
	if iso == "" {
		return nil
	}
	return []string{"-metadata", "location=" + iso}
}

// targetExt is the container a source of each kind converts into: video to
// .mp4, audio to .m4a. Both are the same MP4 container — the extension is
// what tells the scanner which kind the result is (KindForExt), and what
// tells players and the dashboard how to treat it. Converting a .wav to
// something named .mp4 would index it as a video with no picture.
//
// Anything whose kind is unknown falls back to .mp4, which cannot happen
// through the CLI (its source list is built from the same extension tables)
// but keeps the engine total.
func targetExt(name string) string {
	if kind, ok := KindForExt(name); ok && kind == config.MediaTypeAudio {
		return ".m4a"
	}
	return ".mp4"
}

// relPath renders p relative to base for log messages and record paths,
// falling back to the base name if that is not possible.
func relPath(base, p string) string {
	if rel, err := filepath.Rel(base, p); err == nil {
		return filepath.ToSlash(rel)
	}
	return filepath.Base(p)
}
