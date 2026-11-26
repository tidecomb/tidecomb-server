package cli

import (
	"fmt"
	"math/rand/v2"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tidecomb/tidecomb-server/internal/search"
)

var searchQuery search.Query
var searchMissing []string
var searchOutput string

var searchCmd = &cobra.Command{
	Use:   "search [full-text query]",
	Short: "Search the media database",
	Long: `Search media files by metadata. All criteria combine with AND.
Positional arguments form an FTS5 full-text query over every
text field (title, artist, album, album artist, genre, comment, date,
catalog number, and path); quoted phrases and -negation are supported
(whole-word matching; no in-word prefix).

Use --missing to find files lacking key tags (e.g. --missing genre,rating);
ratings come only from the file's tags.`,
	Example: `  tidecomb search --genre Drama --min-rating 4
  tidecomb search "road trip"
  tidecomb search --artist smith -o json
  tidecomb search --missing genre,rating --library videos`,
	RunE: func(cmd *cobra.Command, args []string) error {
		format, err := parseFormat(searchOutput)
		if err != nil {
			return err
		}
		searchQuery.Text = strings.Join(args, " ")
		// --sort random with no --seed picks a fresh order per run.
		// Defaulting the seed to 0 instead would make "random" mean one
		// fixed order, which is the opposite of what was asked for.
		if searchQuery.Sort == search.SortRandom && !cmd.Flags().Changed("seed") {
			searchQuery.Seed = rand.Int64()
		}
		for _, m := range searchMissing {
			for _, field := range strings.Split(m, ",") {
				if field = strings.TrimSpace(field); field != "" {
					searchQuery.Missing = append(searchQuery.Missing, field)
				}
			}
		}

		store, err := openStore()
		if err != nil {
			return err
		}
		defer store.Close()

		results, totals, err := search.Run(cmd.Context(), store, searchQuery)
		if err != nil {
			return err
		}

		rows := make([][]string, 0, len(results))
		for _, r := range results {
			rows = append(rows, []string{
				r.Library, cell(r.Rating), orDash(r.Genre), orDash(r.Artist),
				orDash(r.Title), r.Path,
			})
		}
		headers := []string{"LIBRARY", "RATING", "GENRE", "ARTIST", "TITLE", "PATH"}
		if err := printResult(cmd.OutOrStdout(), format, headers, rows, results); err != nil {
			return err
		}
		if format == FormatTabular {
			shown := len(results)
			if searchQuery.Limit > 0 && totals.Total > int64(shown+searchQuery.Offset) {
				fmt.Fprintf(cmd.ErrOrStderr(), "%d shown of %d match(es)\n", shown, totals.Total)
			} else {
				fmt.Fprintf(cmd.ErrOrStderr(), "%d file(s)\n", totals.Total)
			}
		}
		return nil
	},
}

func orDash(s *string) string {
	if s == nil {
		return "-"
	}
	return *s
}

func cell(n *int) string {
	if n == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *n)
}

func init() {
	f := searchCmd.Flags()
	f.StringVarP(&searchQuery.Library, "library", "l", "", "restrict to one library id")
	f.StringVar(&searchQuery.PathContains, "path", "", "substring of the relative path, or an ls-style glob (*, ?)")
	f.StringVarP(&searchQuery.Genre, "genre", "g", "", "exact genre (case-insensitive)")
	f.StringVar(&searchQuery.Album, "album", "", "exact album (case-insensitive)")
	f.StringVar(&searchQuery.AlbumArtist, "album-artist", "", "exact album artist (case-insensitive)")
	f.StringVar(&searchQuery.ArtistContains, "artist", "", "substring of artist")
	f.StringVar(&searchQuery.CommentContains, "comment", "", "substring of comment")
	f.StringVar(&searchQuery.Keyword, "keyword", "", "exact keyword(s), comma-separated; all must be present (case-insensitive)")
	f.IntVar(&searchQuery.MinRating, "min-rating", 0, "minimum star rating (1-5)")
	f.StringSliceVar(&searchQuery.Kinds, "kind", nil,
		"restrict to media kinds ("+strings.Join(search.ValidKinds, ", ")+"); repeatable or comma-separated")
	f.BoolVar(&searchQuery.HasGPS, "has-gps", false, "only files carrying GPS coordinates")
	f.BoolVar(&searchQuery.HasChapters, "has-chapters", false, "only files carrying chapter marks")
	f.BoolVar(&searchQuery.HasSubtitles, "has-subtitles", false, "only files carrying a subtitle track")
	f.Float64SliceVar(&searchQuery.BBox, "bbox", nil, "geographic bounding box minLon,minLat,maxLon,maxLat")
	f.StringVar(&searchQuery.DateFrom, "date-from", "", "earliest capture date, inclusive (YYYY, YYYY-MM or YYYY-MM-DD)")
	f.StringVar(&searchQuery.DateTo, "date-to", "", "latest capture date, inclusive (YYYY, YYYY-MM or YYYY-MM-DD)")
	f.StringSliceVar(&searchMissing, "missing", nil,
		"fields that must be unset ("+strings.Join(search.MissingFields, ", ")+"); repeatable or comma-separated")
	f.StringVar(&searchQuery.Sort, "sort", "", "sort key ("+strings.Join(search.SortKeyNames(), ", ")+"); default library then path")
	f.BoolVar(&searchQuery.Desc, "desc", false, "reverse the sort order")
	f.Int64Var(&searchQuery.Seed, "seed", 0,
		"shuffle seed for --sort random; the same seed repeats an order (default: a new one each run)")
	f.IntVar(&searchQuery.Limit, "limit", 0, "maximum results (0 = unlimited)")
	f.IntVar(&searchQuery.Offset, "offset", 0, "results to skip (pagination)")
	f.StringVarP(&searchOutput, "output", "o", string(FormatTabular), "output format: tabular, json, or yaml")
	rootCmd.AddCommand(searchCmd)
}
