package cli

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/loudness"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

var (
	scanRefreshAll   bool
	scanVerify       bool
	scanSkipMetadata bool
	scanJobs         int
	scanVerbose      bool
)

// selectMode maps the mutually-reinforcing --refresh-all/--verify flags to
// the extraction tier. --refresh-all already extracts everything, so it
// subsumes --verify: hashing files to decide whether to do work that is
// happening anyway would be wasted I/O.
func selectMode() scan.SelectMode {
	switch {
	case scanRefreshAll:
		return scan.SelectAll
	case scanVerify:
		return scan.SelectVerify
	default:
		return scan.SelectPending
	}
}

var scanCmd = &cobra.Command{
	Use:   "scan [library-id ...]",
	Short: "Scan libraries and sync discovered media files to the database",
	Long: "Walks each library's base path, upserts every media file found, and " +
		"purges records for files that no longer exist. Then extracts metadata " +
		"(MP4 tags and ffprobe technical info) for new or changed files. With no " +
		"arguments all configured libraries are scanned; libraries whose path is " +
		"not mounted are skipped as offline (their records are kept). Last, " +
		"measures the loudness of audio files that have not been measured, which " +
		"decodes each one; interrupt it at any time and the next scan carries on.",
	RunE: func(cmd *cobra.Command, args []string) error {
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
		var failed bool
		var scanned []config.Library // for the loudness pass, after every scan is done
		for _, lib := range libs {
			res, err := scan.Scan(ctx, store, lib)
			switch {
			case errors.Is(err, scan.ErrNotMounted):
				fmt.Fprintf(out, "%s: skipped (path not mounted, library offline); keeping existing records\n", lib.ID)
				continue
			case err != nil:
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: scan failed: %v\n", lib.ID, err)
				failed = true
				continue
			}
			fmt.Fprintf(out, "%s: %d files (%s) in %s — %d added, %d updated, %d moved, %d unchanged, %d purged\n",
				lib.ID, res.Found, humanSize(res.TotalSize), res.Elapsed.Round(res.Elapsed/100+1),
				res.Added, res.Updated, res.Moved, res.Unchanged, res.Purged)
			if scanSkipMetadata {
				continue
			}
			meta, err := scan.RefreshMetadata(ctx, store, lib, scan.MetaOptions{
				Mode:      selectMode(),
				Workers:   scanJobs,
				ProgressW: cmd.ErrOrStderr(),
				Verbose:   scanVerbose,
			})
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: metadata refresh failed: %v\n", lib.ID, err)
				failed = true
				continue
			}
			scanned = append(scanned, lib)
			normNote := ""
			if meta.Normalized > 0 {
				normNote = fmt.Sprintf(", %d normalized", meta.Normalized)
			}
			if meta.Backfilled > 0 {
				normNote += fmt.Sprintf(", %d date-backfilled", meta.Backfilled)
			}
			if meta.Embedded > 0 {
				normNote += fmt.Sprintf(", %d thumbnail-embedded", meta.Embedded)
			}
			fmt.Fprintf(out, "%s: metadata — %d pending, %d updated, %d failed%s\n",
				lib.ID, meta.Pending, meta.Updated, meta.Failed, normNote)
			// A bare count is not actionable. --verbose already lists every
			// file; without it, name the ones that failed and why, since
			// that is the only thing the user can do something about.
			if !scanVerbose {
				for _, f := range meta.Failures {
					fmt.Fprintf(cmd.ErrOrStderr(), "  ✗ %s (%s)\n", f.Path, f.Reason)
				}
				if n := meta.Failed - len(meta.Failures); n > 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "  … and %d more\n", n)
				}
			}
			// Truncated files are named whether or not --verbose is set:
			// they are not extraction failures, so the counts above say
			// nothing about them, and such a file reads and half-plays well
			// enough that nothing else will ever mention it.
			if meta.Incomplete > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: %d incomplete — media is missing from these files\n",
					lib.ID, meta.Incomplete)
				for _, i := range meta.IncompleteFiles {
					fmt.Fprintf(cmd.ErrOrStderr(), "  ! %s (%d bytes short)\n", i.Path, i.Missing)
				}
				if n := meta.Incomplete - len(meta.IncompleteFiles); n > 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "  … and %d more\n", n)
				}
			}
			// Same reasoning as Incomplete: these files extracted fine, so
			// the counts above say nothing about them, and a silently
			// unset date is otherwise invisible until someone goes looking
			// for it.
			if meta.BackfillFailed > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: %d date backfill failed\n",
					lib.ID, meta.BackfillFailed)
				for _, b := range meta.BackfillFailures {
					fmt.Fprintf(cmd.ErrOrStderr(), "  ! %s (%s)\n", b.Path, b.Reason)
				}
				if n := meta.BackfillFailed - len(meta.BackfillFailures); n > 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "  … and %d more\n", n)
				}
			}
			// Same reasoning as BackfillFailed: these files extracted fine,
			// so the counts above say nothing about them.
			if meta.EmbedFailed > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: %d thumbnail embed failed\n",
					lib.ID, meta.EmbedFailed)
				for _, e := range meta.EmbedFailures {
					fmt.Fprintf(cmd.ErrOrStderr(), "  ! %s (%s)\n", e.Path, e.Reason)
				}
				if n := meta.EmbedFailed - len(meta.EmbedFailures); n > 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "  … and %d more\n", n)
				}
			}
		}
		for _, lib := range scanned {
			if err := measureLoudness(cmd, store, lib); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: measuring loudness failed: %v\n", lib.ID, err)
				failed = true
			}
		}
		if failed {
			return fmt.Errorf("one or more libraries failed to scan")
		}
		return nil
	},
}

// measureLoudness measures the audio files of lib that have no loudness yet,
// all of them after --refresh-all. Silent when there is nothing to measure.
func measureLoudness(cmd *cobra.Command, store *db.Store, lib config.Library) error {
	ctx := cmd.Context()
	n, err := store.CountLoudnessPending(ctx, lib.ID)
	if err != nil || n == 0 {
		return err
	}
	if !loudness.Available(ctx) {
		fmt.Fprintf(cmd.ErrOrStderr(), "%s: %d audio files not measured for loudness: "+
			"ffmpeg, with its ebur128 filter, was not found on PATH\n", lib.ID, n)
		return nil
	}
	res, err := scan.MeasureLoudness(ctx, store, lib, func(done, total int) {
		if done%100 == 0 && done > 0 {
			fmt.Fprintf(cmd.ErrOrStderr(), "  loudness: %d/%d\n", done, total)
		}
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s: loudness — %d measured, %d silent, %d unreadable, %d left for the next scan\n",
		lib.ID, res.Measured, res.Silent, res.Unreadable, res.Skipped)
	return nil
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func init() {
	scanCmd.Flags().BoolVar(&scanRefreshAll, "refresh-all", false,
		"re-extract metadata for every file, not just new or changed ones")
	scanCmd.Flags().BoolVar(&scanVerify, "verify", false,
		"detect changed files by content signature as well as size and mtime, "+
			"catching edits made by tools that preserve the modification time "+
			"(reads ~128 KiB per file)")
	scanCmd.Flags().BoolVar(&scanSkipMetadata, "skip-metadata", false,
		"skip the metadata extraction phase")
	scanCmd.Flags().IntVar(&scanJobs, "jobs", 8,
		"parallel metadata extraction workers")
	scanCmd.Flags().BoolVarP(&scanVerbose, "verbose", "v", false,
		"log each file's extracted metadata (or why it failed) as it is written")
	rootCmd.AddCommand(scanCmd)
}
