package cli

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/convert"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

var (
	convertApply   bool
	convertQuality string
	convertTrash   string
)

// convertTrashDefault is where retired originals go, relative to the
// library base. It is dot-prefixed so the scan walk skips it, which is what
// keeps converted-away originals out of the index.
//
// It is the same trash the dashboard's delete action uses: one per library
// rather than one per feature, so whatever eventually manages the trash
// manages all of it.
const convertTrashDefault = trash.Dir

// convertVideoExts and convertAudioExts are the legacy source formats this
// command offers to normalize, into .mp4 and .m4a respectively.
//
// The list is short on purpose. A format belongs here only if converting it
// is a plain improvement for a legacy file, and a format is NOT added merely
// because it is old: .mkv, .mp3, .flac, .ogg and .opus all carry ratings and
// tags natively and are supported as they are, and .mov is standard MP4
// metadata that tagnormalize already heals in place. Offering to rewrite
// those would be churn.
//
// .aac and .wav are here despite internal/id3 now reading their POPM
// ratings — they work untouched, and converting them is purely the user's
// choice about what to keep on disk. Adding another format is a list entry:
// the engine derives its own target container from the extension.
var (
	convertVideoExts = []string{".avi"}
	convertAudioExts = []string{".aac", ".wav", ".wma"}
)

// sourceExtsFor returns the legacy extensions in scope for a library, by the
// kinds its type can hold — so an audio library converts audio, a video
// library video, and a mixed library both. An empty result means the library
// has nothing this command applies to.
func sourceExtsFor(t config.MediaType) []string {
	kinds := config.KindsFor(t)
	var exts []string
	if config.HasKind(kinds, config.MediaTypeVideo) {
		exts = append(exts, convertVideoExts...)
	}
	if config.HasKind(kinds, config.MediaTypeAudio) {
		exts = append(exts, convertAudioExts...)
	}
	return exts
}

var convertCmd = &cobra.Command{
	Use:   "convert [library-id ...]",
	Short: "Convert legacy media files to the MP4 container (video .mp4, audio .m4a)",
	Long: "Converts legacy formats into the MP4 container: video (.avi) to .mp4, " +
		"audio (.aac, .wav, .wma) to .m4a.\n\n" +
		"Nothing here is required. Every format the library indexes stays playable " +
		"and searchable as it is, and .aac and .wav carry star ratings in place " +
		"today. AVI is the one format that genuinely cannot be tagged at all — it " +
		"has no rating model, so an .avi can never hold a title, star rating or " +
		"chapters while it stays an .avi. The rest is offered because you may " +
		"simply prefer not to keep legacy formats around; it is your call.\n\n" +
		"Video is never re-encoded. A file whose video codec MP4 cannot carry — " +
		"DivX 3, Cinepak, DV and similar — is refused and reported rather than " +
		"silently degraded, so converting a video library is lossless or it does " +
		"not happen.\n\n" +
		"Audio is different and worth reading twice. Converting an audio file " +
		"re-encodes it to AAC unless it is already AAC or ALAC, so converting a " +
		"lossless .wav LOSES QUALITY, and converting a .wma re-encodes an already " +
		"lossy file. Use --quality (or the library's preset) to choose the " +
		"bitrate. The dry run below names every file and says which are copies " +
		"and which are re-encodes.\n\n" +
		"This is not a way to save space on video: a container change leaves the " +
		"streams byte-identical.\n\n" +
		"Reports what it would do and changes nothing unless --apply is given. " +
		"Converted originals are moved to " + convertTrashDefault + "/ inside the " +
		"library rather than deleted, so a conversion can be undone.",
	RunE: func(cmd *cobra.Command, args []string) error {
		quality, err := convert.ParseQuality(convertQuality)
		if err != nil {
			return err
		}
		store, err := openStore()
		if err != nil {
			return err
		}
		defer store.Close()
		ctx := cmd.Context()

		var libs []config.Library
		if len(args) > 0 {
			for _, id := range args {
				lib, err := store.GetLibrary(ctx, id)
				if err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return fmt.Errorf("no library with id %q", id)
					}
					return err
				}
				libs = append(libs, *lib)
			}
		} else if libs, err = store.ListLibraries(ctx); err != nil {
			return err
		}

		out := cmd.OutOrStdout()
		errW := cmd.ErrOrStderr()
		var total scan.ConvertResult
		var failed bool

		for _, lib := range libs {
			exts := sourceExtsFor(lib.Type)
			if len(exts) == 0 {
				continue // photo-only library: nothing here applies
			}
			// The library's own preset wins unless the flag was given, so
			// there is one definition of quality per library and the flag is
			// a deliberate override.
			q := quality
			if !cmd.Flags().Changed("quality") {
				q = convert.Quality(lib.ConvertQuality).OrDefault()
			}

			res, err := scan.ConvertContainers(ctx, store, lib, scan.ConvertOptions{
				Exts:      exts,
				Quality:   q,
				TrashDir:  convertTrash,
				DryRun:    !convertApply,
				ProgressW: out,
			})
			if err != nil {
				fmt.Fprintf(errW, "%s: conversion failed: %v\n", lib.ID, err)
				failed = true
				continue
			}
			total.Converted += res.Converted
			total.Planned += res.Planned
			total.Refused += res.Refused
			total.Failed += res.Failed
			total.Skipped += res.Skipped
		}

		// Counts go to stderr so piped output stays clean, matching the
		// kubectl-style convention the other commands use.
		fmt.Fprintln(errW, summarize(total, convertApply))
		if !convertApply && (total.Planned > 0 || total.Refused > 0) {
			fmt.Fprintln(errW, "re-run with --apply to convert")
		}
		if failed {
			return fmt.Errorf("one or more libraries failed")
		}
		return nil
	},
}

// summarize renders the one-line tally.
func summarize(r scan.ConvertResult, applied bool) string {
	var parts []string
	if applied {
		parts = append(parts, fmt.Sprintf("%d converted", r.Converted))
	} else {
		parts = append(parts, fmt.Sprintf("%d to convert", r.Planned))
	}
	if r.Refused > 0 {
		parts = append(parts, fmt.Sprintf("%d refused", r.Refused))
	}
	if r.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", r.Failed))
	}
	if r.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", r.Skipped))
	}
	return strings.Join(parts, ", ")
}

func init() {
	convertCmd.Flags().BoolVar(&convertApply, "apply", false,
		"actually convert; without this the command only reports what it would do")
	convertCmd.Flags().StringVar(&convertQuality, "quality", "",
		"audio re-encode preset when the source audio cannot be copied: low, medium or high "+
			"(default: the library's own setting)")
	convertCmd.Flags().StringVar(&convertTrash, "trash-dir", convertTrashDefault,
		"where converted originals are kept, relative to the library base; empty deletes them")
	rootCmd.AddCommand(convertCmd)
}
