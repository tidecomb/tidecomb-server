package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/similar"
	"github.com/tidecomb/tidecomb-server/internal/similarreport"
)

var (
	similarOutput        string
	similarMinSize       int64
	similarThreads       int
	similarMaxDifference int
	similarHashSize      int
	similarHashAlg       string
	similarTolerance     int
	similarScanDuration  int
	similarMusicFields   string
	similarApproximate   bool
	similarIgnoreSize    bool
	similarIgnoreRes     bool
	similarCacheDir      string
)

// similarFile is one member of a group, after czkawka's absolute path has
// been rejoined to the index.
type similarFile struct {
	// ID is the record id, absent when the file is not indexed.
	ID string `json:"id,omitempty" yaml:"id,omitempty"`
	// Library and Path are the library id and the library-relative path —
	// what the user recognizes. The absolute path czkawka reported is
	// deliberately not echoed; it is an implementation detail of the scan.
	Library string `json:"library" yaml:"library"`
	Path    string `json:"path" yaml:"path"`
	Size    int64  `json:"size" yaml:"size"`
	// Difference is the perceptual distance from the group's first member.
	// Photos only — czkawka reports no per-file score for video or audio.
	Difference int     `json:"difference,omitempty" yaml:"difference,omitempty"`
	Width      int     `json:"width,omitempty" yaml:"width,omitempty"`
	Height     int     `json:"height,omitempty" yaml:"height,omitempty"`
	Duration   float64 `json:"duration,omitempty" yaml:"duration,omitempty"`
	Codec      string  `json:"codec,omitempty" yaml:"codec,omitempty"`
	Bitrate    int64   `json:"bitrate,omitempty" yaml:"bitrate,omitempty"`
	Title      string  `json:"title,omitempty" yaml:"title,omitempty"`
	Artist     string  `json:"artist,omitempty" yaml:"artist,omitempty"`
}

type similarGroup struct {
	Files []similarFile `json:"files" yaml:"files"`
}

type similarResult struct {
	Kind       string         `json:"kind" yaml:"kind"`
	Libraries  []string       `json:"libraries" yaml:"libraries"`
	Groups     []similarGroup `json:"groups" yaml:"groups"`
	GroupCount int            `json:"group_count" yaml:"group_count"`
	FileCount  int            `json:"file_count" yaml:"file_count"`
	// Unindexed counts result files that are on disk but not in the index —
	// a scan is overdue, or the file is of a type we do not index. Reported
	// rather than hidden, because a group that looks like two copies when
	// it is really three is a bad basis for deleting one.
	Unindexed int `json:"unindexed,omitempty" yaml:"unindexed,omitempty"`
	// DroppedGroups counts groups that fell below two members once the
	// unindexed files were removed, and so are not shown at all. Without
	// this a whole match disappears with nothing to explain it.
	DroppedGroups int `json:"dropped_groups,omitempty" yaml:"dropped_groups,omitempty"`
}

var similarCmd = &cobra.Command{
	Use:   "similar <photo|video|audio> [library-id ...]",
	Short: "Find perceptually similar media across libraries",
	Long: "Finds media that is similar but not identical — a photo re-exported at " +
		"another size, a video re-encoded at a lower bitrate, the same song ripped " +
		"twice. Those share no bytes and no file size, so the exact-duplicate finder " +
		"(which groups on a content signature, for free, from the index) cannot see " +
		"them; this reads and perceptually hashes the files themselves, via czkawka.\n\n" +
		"One run covers every named library at once, because the same file duplicated " +
		"across two libraries is the common finding. With no library arguments, every " +
		"library that can hold the given kind is scanned — including mixed libraries. " +
		"Offline libraries are skipped.\n\n" +
		"Results are grouped; within a group the first file is the one the others were " +
		"compared against. Nothing is deleted or modified.",
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		format, err := parseFormat(similarOutput)
		if err != nil {
			return err
		}
		kind := args[0]
		switch kind {
		case similar.KindPhoto, similar.KindVideo, similar.KindAudio:
		default:
			return fmt.Errorf("unknown kind %q (supported: photo, video, audio)", kind)
		}
		if !similar.Available() {
			return fmt.Errorf("%s is not installed (it is optional; install it and put it on PATH)", similar.Binary)
		}

		store, err := openStore()
		if err != nil {
			return err
		}
		defer store.Close()
		ctx := cmd.Context()

		libs, err := similarLibraries(ctx, store, kind, args[1:])
		if err != nil {
			return err
		}
		errW := cmd.ErrOrStderr()
		online, offline := similarreport.Online(libs)
		for _, lib := range offline {
			fmt.Fprintf(errW, "%s: skipped (path not mounted, library offline)\n", lib.ID)
		}
		if len(online) == 0 {
			return fmt.Errorf("no online libraries hold %s files", kind)
		}

		cacheDir, err := similarCache()
		if err != nil {
			return err
		}
		dirs := make([]string, len(online))
		names := make([]string, len(online))
		for i, lib := range online {
			dirs[i] = lib.Path
			names[i] = lib.ID
		}

		fmt.Fprintf(errW, "scanning %d librar%s for similar %s files (this reads file contents)…\n",
			len(online), plural(len(online), "y", "ies"), kind)

		// Hand czkawka the terminal when there is one, so its own progress
		// bar renders (it reports the scan, hash and compare phases with
		// counts). It draws nothing into a pipe, so when output is
		// redirected we print our own elapsed-time heartbeat instead —
		// either way a run measured in hours is never silent.
		progress := terminalFile(errW)
		if progress == nil {
			stop := make(chan struct{})
			defer close(stop)
			go heartbeat(ctx, errW, stop)
		}

		groups, err := similar.Run(ctx, similar.Options{
			Progress:              progress,
			Kind:                  kind,
			Dirs:                  dirs,
			MinSize:               similarMinSize,
			Threads:               similarThreads,
			MaxDifference:         similarMaxDifference,
			HashSize:              similarHashSize,
			HashAlg:               similarHashAlg,
			IgnoreSameSize:        similarIgnoreSize,
			IgnoreSameResolution:  similarIgnoreRes,
			Tolerance:             similarTolerance,
			ScanDuration:          similarScanDuration,
			MusicSimilarity:       similarMusicFields,
			ApproximateComparison: similarApproximate,
		}, cacheDir)
		if err != nil {
			return err
		}

		res, err := resolveGroups(ctx, store, online, kind, names, groups)
		if err != nil {
			return err
		}

		headers, rows := similarRows(res)
		if err := printResult(cmd.OutOrStdout(), format, headers, rows, res); err != nil {
			return err
		}
		// Counts go to stderr so piped JSON stays clean.
		if format == FormatTabular {
			fmt.Fprintf(errW, "%d group%s, %d file%s\n",
				res.GroupCount, plural(res.GroupCount, "", "s"),
				res.FileCount, plural(res.FileCount, "", "s"))
		}
		if res.Unindexed > 0 {
			fmt.Fprintf(errW, "note: %d matched file%s not in the index (run `tidecomb scan`); omitted above\n",
				res.Unindexed, plural(res.Unindexed, " is", "s are"))
			if res.DroppedGroups > 0 {
				fmt.Fprintf(errW, "      %d group%s left with a single file and %s not shown\n",
					res.DroppedGroups, plural(res.DroppedGroups, "", "s"),
					plural(res.DroppedGroups, "is", "are"))
			}
		}
		return nil
	},
}

// similarLibraries resolves the libraries to scan: the named ones, or every
// library whose type can hold the kind (similarreport.Libraries, the same
// selection a server run makes).
func similarLibraries(ctx context.Context, store *db.Store, kind string, ids []string) ([]config.Library, error) {
	if len(ids) == 0 {
		return similarreport.Libraries(ctx, store, kind)
	}
	libs := make([]config.Library, 0, len(ids))
	for _, id := range ids {
		lib, err := store.GetLibrary(ctx, id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("no library with id %q", id)
			}
			return nil, err
		}
		if !similarreport.HoldsKind(*lib, kind) {
			return nil, fmt.Errorf("library %q is type %q and holds no %s files", id, lib.Type, kind)
		}
		libs = append(libs, *lib)
	}
	return libs, nil
}

// resolveGroups rejoins czkawka's paths to the index through
// similarreport.Resolve — the same mapping a server run stores — and flattens
// the report back into the CLI's own output shape, with the provider's
// per-file details a stored report deliberately does not keep.
func resolveGroups(ctx context.Context, store *db.Store, libs []config.Library, kind string, names []string, groups []similar.Group) (*similarResult, error) {
	rep, err := similarreport.Resolve(ctx, store, libs, kind, groups)
	if err != nil {
		return nil, err
	}
	res := &similarResult{
		Kind: kind, Libraries: names, Groups: make([]similarGroup, 0, len(rep.Groups)),
		Unindexed: rep.Unindexed, DroppedGroups: rep.DroppedGroups,
	}
	for _, g := range rep.Groups {
		files := make([]similarFile, len(g.Members))
		for i, m := range g.Members {
			f := m.Found
			files[i] = similarFile{
				ID: m.ID, Library: m.Library, Path: m.RelPath,
				Size: f.Size, Difference: f.Difference,
				Width: f.Width, Height: f.Height, Duration: f.Duration,
				Codec: f.Codec, Bitrate: f.Bitrate,
				Title: f.Title, Artist: f.Artist,
			}
		}
		res.Groups = append(res.Groups, similarGroup{Files: files})
		res.FileCount += len(files)
	}
	res.GroupCount = len(res.Groups)
	return res, nil
}

func similarRows(res *similarResult) ([]string, [][]string) {
	headers := []string{"GROUP", "LIBRARY", "PATH", "SIZE", "DIFF", "DETAIL", "ID"}
	var rows [][]string
	for i, g := range res.Groups {
		for _, f := range g.Files {
			diff := ""
			if res.Kind == similar.KindPhoto {
				diff = strconv.Itoa(f.Difference)
			}
			rows = append(rows, []string{
				strconv.Itoa(i + 1), f.Library, f.Path,
				humanSize(f.Size), diff, similarDetail(res.Kind, f), f.ID,
			})
		}
	}
	return headers, rows
}

// similarDetail is the one column that differs by kind: what a user needs in
// order to pick which copy to keep. For a photo that is its resolution, for
// a video its dimensions and length, for a song its bitrate.
func similarDetail(kind string, f similarFile) string {
	switch kind {
	case similar.KindPhoto:
		return fmt.Sprintf("%dx%d", f.Width, f.Height)
	case similar.KindVideo:
		return fmt.Sprintf("%dx%d, %s", f.Width, f.Height, durationLabel(f.Duration))
	default:
		if f.Bitrate > 0 {
			return fmt.Sprintf("%d kbps, %s", f.Bitrate, durationLabel(f.Duration))
		}
		return durationLabel(f.Duration)
	}
}

func durationLabel(sec float64) string {
	if sec <= 0 {
		return "-"
	}
	total := int(sec + 0.5)
	if h := total / 3600; h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, (total%3600)/60, total%60)
	}
	return fmt.Sprintf("%d:%02d", total/60, total%60)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// terminalFile reports w as an *os.File when it is a terminal, and nil
// otherwise. czkawka's progress bar is drawn by indicatif, which disables
// itself unless the descriptor it writes to is a character device — so this
// is what decides between its progress reporting and ours.
func terminalFile(w io.Writer) *os.File {
	f, ok := w.(*os.File)
	if !ok {
		return nil
	}
	st, err := f.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return nil
	}
	return f
}

// heartbeatInterval is how often a non-interactive run reports that it is
// still going. Long enough not to fill a log, short enough that a redirected
// run does not look hung.
const heartbeatInterval = 30 * time.Second

func heartbeat(ctx context.Context, w io.Writer, stop <-chan struct{}) {
	start := time.Now()
	t := time.NewTicker(heartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			fmt.Fprintf(w, "  … still scanning (%s elapsed)\n", time.Since(start).Round(time.Second))
		}
	}
}

// similarCache resolves czkawka's hash cache directory. It lives under the
// data dir so it persists: an unchanged file keeps its perceptual hash, and
// a second run skips nearly all the decoding the first one did.
func similarCache() (string, error) {
	if similarCacheDir != "" {
		return similarCacheDir, nil
	}
	dataDir, err := resolveDataDir("")
	if err != nil {
		return "", err
	}
	return filepath.Join(dataDir, "czkawka"), nil
}

func init() {
	f := similarCmd.Flags()
	f.StringVarP(&similarOutput, "output", "o", string(FormatTabular), "output format: tabular, json, yaml")
	f.Int64Var(&similarMinSize, "min-size", 0, "ignore files smaller than this many bytes (0 = czkawka's default)")
	f.IntVar(&similarThreads, "threads", 0, "worker threads (0 = all cores)")
	f.StringVar(&similarCacheDir, "cache-dir", "", "czkawka hash cache directory (default: {data-dir}/czkawka)")

	f.IntVar(&similarMaxDifference, "max-difference", 0,
		"photo similarity tolerance 0-40; higher matches more loosely (0 = czkawka's default of 5)")
	f.IntVar(&similarHashSize, "hash-size", 0, "photo perceptual hash size: 8, 16, 32 or 64 (0 = default)")
	f.StringVar(&similarHashAlg, "hash-alg", "",
		"photo hash algorithm: Gradient, Mean, Blockhash, VertGradient, DoubleGradient, Median")
	f.BoolVar(&similarIgnoreSize, "ignore-same-size", false,
		"skip matches whose files are the same size (those are already found by the exact-duplicate tool)")
	f.BoolVar(&similarIgnoreRes, "ignore-same-resolution", false, "skip matches with identical dimensions")

	f.IntVar(&similarTolerance, "tolerance", 0, "video frame-difference tolerance 0-20 (0 = czkawka's default of 10)")
	f.IntVar(&similarScanDuration, "scan-duration", 0, "seconds of each video to sample (0 = czkawka's default)")

	f.StringVar(&similarMusicFields, "music-fields", "",
		"comma-separated tags that must agree for audio: track_title, track_artist, year, bitrate, genre, length")
	f.BoolVar(&similarApproximate, "approximate", false, "tolerate minor tag variations when comparing audio")

	rootCmd.AddCommand(similarCmd)
}
