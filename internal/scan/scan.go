// Package scan discovers media files in a library and syncs them to
// the database.
package scan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// ErrNotMounted reports that a library's base path does not exist. The
// caller treats this as an "offline" skip rather than a failure; records
// are never purged when the base path is missing.
var ErrNotMounted = errors.New("library path not mounted")

// batchSize bounds each find/bulkWrite round trip so a library of
// millions of files never loads all state into memory at once.
const batchSize = 1000

// rawPhoto are camera RAW formats. They index as photos — searchable,
// deduplicated by csig, thumbnailed from their embedded JPEG preview. Kept as
// a separate group so the set is easy to extend (.cr3/.nef/.arw/.dng/…) and so
// IsRawPhoto can name them for the RAW-specific thumbnail path (ffmpeg cannot
// decode RAW). See TC-0024.
//
// ⚠️ This used to say RAW was "not editable in place (internal/photowrite
// needs a real JPEG)". That was never true of metadata and was never enforced:
// nothing on the write path consults IsRawPhoto, so editableMediaType has
// always handed a .cr2 to exiftool, which writes EXIF into TIFF-based RAW
// perfectly well. Corrected 2026-08-25, when geo backfill made it matter —
// files that never captured a location are disproportionately RAW, so the
// stale rule would have excluded the exact case the feature exists for. The
// round trip is now asserted rather than assumed: see TestWriteRoundTripGPS
// in internal/photowrite. Pixel editing is a different question and is what
// conversion is for.
var rawPhoto = []string{".cr2"}

// extsByKind lists the media file extensions of each kind. It is flattened
// into extKinds; the grouping here is just how it is maintained.
var extsByKind = map[config.MediaType][]string{
	config.MediaTypeVideo: {
		".avi", ".flv", ".m4v", ".mkv", ".mov", ".mp4", ".mpeg", ".mpg",
		".ts", ".webm", ".wmv",
	},
	config.MediaTypePhoto: append([]string{".heic", ".heif", ".jpeg", ".jpg", ".png"}, rawPhoto...),
	config.MediaTypeAudio: {
		".aac", ".flac", ".m4a", ".m4b", ".mp3", ".ogg", ".opus", ".wav",
		".wma",
	},
}

// extKinds is the single authority for a file's media kind. Extension is
// the only signal available at walk time, before any metadata is read, so
// it decides both whether a file is indexed at all (its kind must be one
// the library type can hold — config.KindsFor) and what its kind is: the
// value stored as doc.type, which then drives extraction, thumbnailing,
// editability and rendering for that file alone.
var extKinds = func() map[string]config.MediaType {
	out := make(map[string]config.MediaType)
	for kind, exts := range extsByKind {
		for _, ext := range exts {
			out[ext] = kind
		}
	}
	return out
}()

// KindForExt returns the media kind implied by a file name's extension,
// and whether the extension is a known media type at all. Note .m4a/.m4b
// are audio while .m4v/.mp4/.mov are video, even though all are MP4
// containers — the container says nothing about how a file is used.
func KindForExt(name string) (config.MediaType, bool) {
	kind, ok := extKinds[strings.ToLower(filepath.Ext(name))]
	return kind, ok
}

// IsRawPhoto reports whether name is a camera RAW file (by extension). RAW
// files index as photos but need a RAW-specific preview path: ffmpeg cannot
// decode them, so the thumbnailer renders their embedded JPEG instead.
func IsRawPhoto(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	for _, e := range rawPhoto {
		if ext == e {
			return true
		}
	}
	return false
}

// Result summarizes one library scan.
type Result struct {
	Found     int
	Added     int
	Updated   int
	Moved     int
	Unchanged int
	Purged    int
	TotalSize int64
	Elapsed   time.Duration
}

type walkedFile struct {
	rel   string
	size  int64
	mtime int64
	kind  config.MediaType
}

// Scan walks lib's base path and syncs the files collection: upserts
// every media file found (in batches), then purges documents not seen
// by this scan.
func Scan(ctx context.Context, s *db.Store, lib config.Library) (*Result, error) {
	if info, err := os.Stat(lib.Path); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%w: %s", ErrNotMounted, lib.Path)
	}
	start := time.Now()
	generation := start.UnixNano()
	res := &Result{}
	kinds := config.KindsFor(lib.Type)

	// Files new to this scan (path/size/mtime), collected so a moved file
	// can be matched against the purge candidates before the purge runs.
	var added []walkedFile

	batch := make([]walkedFile, 0, batchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := syncBatch(ctx, s, lib, generation, batch, res, &added); err != nil {
			return err
		}
		batch = batch[:0]
		return nil
	}

	walkErr := filepath.WalkDir(lib.Path, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") && path != lib.Path {
			if entry.IsDir() {
				// .Trash-1000 and friends on removable media — and, load
				// bearing, the library's own trash.Dir. That skip is the
				// only thing keeping deleted files out of the index: a
				// trashed file keeps its old csig, so if it were walked,
				// reconcileMoves would match it against its own
				// replacement and rewrite that record onto the trash path.
				// Anything that makes dotfiles indexable (a "show hidden"
				// option, a per-library include pattern) must still
				// exclude the trash.
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		kind, known := KindForExt(name)
		if !known || !config.HasKind(kinds, kind) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(lib.Path, path)
		if err != nil {
			return err
		}
		batch = append(batch, walkedFile{
			rel:   filepath.ToSlash(rel),
			size:  info.Size(),
			mtime: info.ModTime().Unix(),
			kind:  kind,
		})
		if len(batch) >= batchSize {
			return flush()
		}
		return nil
	})
	if walkErr != nil {
		return nil, fmt.Errorf("walking %s: %w", lib.Path, walkErr)
	}
	if err := flush(); err != nil {
		return nil, err
	}

	if err := reconcileMoves(ctx, s, lib, generation, added, res); err != nil {
		return nil, fmt.Errorf("reconciling moved files: %w", err)
	}

	purged, err := s.PurgeStale(ctx, lib.ID, generation)
	if err != nil {
		return nil, fmt.Errorf("purging removed files: %w", err)
	}
	res.Purged = purged

	lastScan := start.Unix()
	if err := s.UpdateLibraryStats(ctx, db.Library{
		ID: lib.ID, LastScan: &lastScan,
		FileCount: int64(res.Found), TotalSize: res.TotalSize,
	}); err != nil {
		return nil, fmt.Errorf("updating library stats: %w", err)
	}

	// Measured here because a scan is when a library's cached numbers are
	// refreshed, and the trash is a number of exactly that kind. It cannot come
	// from the index — the walk deliberately skips dot directories, which is
	// the only thing keeping .mm-trash out of it — so a walk is the only
	// source, and doing it once per scan is what lets the dashboard answer
	// "which library needs emptying" without walking every library on a page
	// load or a scrape.
	//
	// A failure here does not fail the scan: the files were indexed correctly,
	// and losing that because a trash directory has become unreadable would be
	// the wrong trade. The stale value keeps its old timestamp and reads as
	// stale.
	//
	// trash.List caps its walk at 50,000 entries, so a trash larger than that
	// reports a floor rather than a total. That is the right trade for a number
	// whose job is "does this need emptying" — but do not present it as exact.
	if listing, err := trash.List(lib.Path, 0); err == nil {
		if err := s.UpdateTrashStats(ctx, lib.ID,
			listing.Bytes, int64(listing.Count), time.Now().Unix()); err != nil {
			return nil, fmt.Errorf("updating trash stats: %w", err)
		}
	}

	res.Elapsed = time.Since(start)
	return res, nil
}

// syncBatch classifies a batch against existing rows (one query), then
// upserts the batch (one transaction), accumulating counts. Files new to
// this scan are appended to *added so move detection can consider them.
func syncBatch(ctx context.Context, s *db.Store, lib config.Library,
	generation int64, batch []walkedFile, res *Result, added *[]walkedFile) error {

	paths := make([]string, len(batch))
	for i, f := range batch {
		paths[i] = f.rel
	}
	existing, err := s.ExistingStats(ctx, lib.ID, paths)
	if err != nil {
		return fmt.Errorf("loading existing files: %w", err)
	}

	stats := make([]db.FileStat, 0, len(batch))
	for _, f := range batch {
		res.Found++
		res.TotalSize += f.size
		if p, ok := existing[f.rel]; !ok {
			res.Added++
			*added = append(*added, f)
		} else if p.Size != f.size || p.Mtime != f.mtime {
			res.Updated++
		} else {
			res.Unchanged++
		}
		stats = append(stats, db.FileStat{
			Path: f.rel, Size: f.size, Mtime: f.mtime, Type: string(f.kind),
		})
	}
	if err := s.UpsertFiles(ctx, lib.ID, generation, stats); err != nil {
		return fmt.Errorf("upserting files: %w", err)
	}
	return nil
}

// reconcileMoves detects files that moved to a new path within the
// library and preserves their record id instead of letting the purge
// delete the old path and the walk insert a fresh row. It matches each
// newly-added file's content signature against the stored signature of a
// purge candidate (a row not seen this scan): identical size + signature
// means the same bytes relocated. Matched stale rows are rewritten onto
// the new path (via Store.ApplyMoves) so the subsequent purge spares
// them. Adds that turned out to be moves are re-counted from Added into
// Moved.
//
// Detection is content-based and only fires for files carrying a stored
// signature from a prior scan; it is scoped to a single library.
func reconcileMoves(ctx context.Context, s *db.Store, lib config.Library,
	generation int64, added []walkedFile, res *Result) error {

	if len(added) == 0 {
		return nil
	}
	stale, err := s.StaleFiles(ctx, lib.ID, generation)
	if err != nil {
		return fmt.Errorf("loading purge candidates: %w", err)
	}
	if len(stale) == 0 {
		return nil
	}

	// Index unconsumed stale rows by content signature (size folded in,
	// so a signature match already implies a size match).
	bySig := make(map[string]*db.StaleFile, len(stale))
	for i := range stale {
		if stale[i].Csig == "" {
			continue
		}
		if _, dup := bySig[stale[i].Csig]; !dup { // greedy 1:1: first wins
			bySig[stale[i].Csig] = &stale[i]
		}
	}
	if len(bySig) == 0 {
		return nil
	}

	var moves []db.Move
	for _, f := range added {
		sig, err := ContentSignature(filepath.Join(lib.Path, filepath.FromSlash(f.rel)))
		if err != nil || sig == "" {
			continue
		}
		match, ok := bySig[sig]
		if !ok || match.Size != f.size {
			continue
		}
		moves = append(moves, db.Move{StaleID: match.ID, NewPath: f.rel, Size: f.size, Mtime: f.mtime})
		delete(bySig, sig) // consume the stale row so it matches only once
	}
	if len(moves) == 0 {
		return nil
	}
	if err := s.ApplyMoves(ctx, lib.ID, generation, moves); err != nil {
		return fmt.Errorf("applying moves: %w", err)
	}
	res.Moved = len(moves)
	res.Added -= len(moves) // these adds were the same files relocated
	return nil
}
