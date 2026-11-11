package cli

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/tidecomb/tidecomb-server/internal/thumbcache"
)

var (
	cacheDataDir string
	cacheMaxAge  time.Duration
	cacheDryRun  bool
)

var cacheCmd = &cobra.Command{
	Use:   "cache",
	Short: "Maintain the on-demand thumbnail/preview cache",
}

var cachePruneCmd = &cobra.Command{
	Use:   "prune",
	Short: "Remove orphaned, stale, and cold entries from the thumbnail cache",
	Long: `Prune the rendered thumbnail/preview cache ({data-dir}/thumbs).

The server renders thumbnails and preview JPEGs on demand and caches them
forever; this reclaims space by removing four kinds of entry:

  orphan  the source file no longer exists in the database
  stale   the source file changed (mtime) since the render was cached
  cold    not accessed within --max-age (0 disables age-based eviction)
  temp    an in-flight render abandoned by a crash

Every removed entry regenerates on demand the next time it is requested,
so pruning only costs a re-render. Files that do not match the cache
naming scheme are left untouched.

The server also runs this on a timer (see the thumb_evict maintenance
job); this command is for running it by hand or from outside the server.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		thumbDir, err := resolveThumbDir(cacheDataDir)
		if err != nil {
			return err
		}
		store, err := openStore()
		if err != nil {
			return err
		}
		defer store.Close()

		res, err := thumbcache.Prune(cmd.Context(), store, thumbDir, cacheMaxAge, cacheDryRun)
		if err != nil {
			return err
		}
		verb := "removed"
		suffix := ""
		if cacheDryRun {
			verb = "would remove"
			suffix = " [dry-run]"
		}
		fmt.Fprintf(cmd.OutOrStdout(),
			"thumbs: %s %d files (%s) — %d orphan, %d stale, %d cold, %d temp; %d kept (%s)%s\n",
			verb, res.Removed, humanSize(res.RemovedBytes),
			res.Orphan, res.Stale, res.Cold, res.Temps, res.Kept, humanSize(res.KeptBytes), suffix)
		return nil
	},
}

func init() {
	cachePruneCmd.Flags().DurationVar(&cacheMaxAge, "max-age", thumbcache.DefaultMaxAge,
		"evict entries not accessed within this duration (0 disables age-based eviction)")
	cachePruneCmd.Flags().StringVar(&cacheDataDir, "data-dir", "",
		"data directory holding the thumbnail cache (also $TIDECOMB_DATA_DIR)")
	cachePruneCmd.Flags().BoolVar(&cacheDryRun, "dry-run", false,
		"report what would be removed without deleting anything")
	cacheCmd.AddCommand(cachePruneCmd)
	rootCmd.AddCommand(cacheCmd)
}
