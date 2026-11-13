package remux

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/cutover"
)

// TempPrefixes are the dot-prefixed names every byte-replacing path in the
// product builds its work file under. Centralized here because the sweeper
// has to recognize all of them and Run only creates three: `.chapmeta-` is
// written directly by internal/chapterwrite (the ffmpeg metadata input for
// a chapter edit) and `.tctag-` by internal/tagwrite (the copy a resizing
// tag write is applied to), neither through Run. `.tccut-` is written
// twice over by the video cutter's write path: once as Run's own
// ffmpeg-output temp (internal/videocut.Write's Prefix "tccut"), and again
// as the hidden scratch file internal/scan.CutFile renames the finished
// cut onto the original's exact path from — either one left behind by a
// crash mid-cut is still swept.
//
// A new prefix belongs in this list. One that is missing is not a small
// leak: the same leading dot that keeps a temp out of the index also keeps
// it out of a file manager's default view, so nothing will ever surface it.
// `.tctag-` is the case in point — it arrived with the protected tag write
// on 2026-08-15, was not registered here, and its temps are the size of the
// media file they copy. `.movconvert-` (internal/scan/movconvert.go's own
// Prefix) turned out to be the same bug, found while adding `.tccut-`: it
// shipped with the mov-convert action and was never added here either.
// `.tcencode-` (video cutter item stage 5) is `.tccut-`'s own dual use
// again, one layer up the stack: internal/scan.ApplyProfileFile's Run
// output temp and the hidden scratch name it renames the finished encode
// onto the original's path from. `.tcsmartcut-` (stage 7, smart cut) is
// wider still: internal/smartcut.Write creates several of these per cut
// (head/middle/tail MPEG-TS segments, a concat list, the joined TS) as
// flat files beside the source — never inside a dot-prefixed
// subdirectory, which this sweep would skip whole and never clean — plus
// Run's own output temp and the hidden scratch rename, exactly like
// `.tccut-`/`.tcencode-` above.
//
// `.subout-`, `.subedit-` and `.thumbembed-` (job-queue item stage 1,
// 2026-09-13) are the fourth recurrence of the exact `.tctag-`/
// `.movconvert-` bug above, caught while planning that item rather than by
// this list catching itself: internal/subwrite.Write (writing a new
// transcript track), internal/subwrite.WriteTrack (editing an existing
// one) and internal/thumbembed.Apply (embedding a cover frame) all call
// Run with no Dst — an in-place rewrite — so `Spec.dst()` returns Src and
// their temps land beside the library file being edited rather than in
// scratch space. Each is Run's own output temp only; none of the three has
// a second hidden-scratch-rename half the way `.tccut-`/`.tcencode-`/
// `.tcsmartcut-` do.
//
// `.subdel-` (subtitle track delete, subwrite.DeleteTrack) is the same
// no-Dst in-place shape as `.subedit-` — caught by
// TestTempPrefixesCoverEveryDstlessSpecLiteral rather than by this list
// missing it silently, which is the whole point of that test.
var TempPrefixes = []string{
	".convert-", ".chapout-", ".tagnorm-", ".chapmeta-", ".tctag-",
	".movconvert-", ".tccut-", ".tcencode-", ".tcsmartcut-",
	".subout-", ".subedit-", ".subdel-", ".thumbembed-",
	".tcrepair-", // internal/server/repair.go's work copy, not via Run
}

// MinOrphanAge is the default age below which a temp is assumed live.
// Generous on purpose: a remux of a multi-gigabyte file over a slow USB
// disk can hold its temp open for a long time, and deleting the output of
// a running ffmpeg is far worse than leaving debris another day.
const MinOrphanAge = 24 * time.Hour

// SweepResult reports what a sweep removed.
type SweepResult struct {
	Removed int
	Bytes   int64
}

// SweepOrphans removes abandoned remux temps under root that have not been
// modified for olderThan, and reports what it freed.
//
// Run builds its temp, commits it with an atomic rename, and removes the
// loser in a defer — correct whenever the operation merely *fails*. What
// it cannot cover is the process dying between create and cleanup: a
// crash, a SIGKILL or a power cut leaves a file nobody will ever find.
// This is the sweep for those, and it deliberately lives on the
// scheduler's timer rather than at the start of a scan, which would be the
// same "attach maintenance to whatever event is nearby" mistake.
//
// Temps are removed in place rather than moved to the trash. Routing them
// there would turn "invisible and self-cleaning" into "accumulating in a
// directory a user has to remember to empty", and would put failed-remux
// debris in front of someone trying to work out what they deleted.
//
// Walk errors on individual entries are skipped rather than aborting the
// sweep: an unreadable subdirectory is a reason to clean less, not a
// reason to clean nothing.
func SweepOrphans(root string, olderThan time.Duration) (SweepResult, error) {
	var res SweepResult
	if olderThan <= 0 {
		olderThan = MinOrphanAge
	}
	cutoff := time.Now().Add(-olderThan)

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			// A failure on the root itself is real: the library is
			// unmounted or unreadable, and reporting a clean sweep would
			// let the caller record a successful run that did nothing.
			if path == root {
				return err
			}
			// Below the root, an entry that cannot be read (permissions,
			// a race with a delete) is skipped; a directory that cannot
			// be opened is skipped whole. Cleaning less is better than
			// not cleaning at all.
			if entry != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := entry.Name()
		if entry.IsDir() {
			// Same rule as the scan walk: never descend into a dot
			// directory. That is what keeps the sweep out of the
			// library's own .tc-trash, whose contents are files a user
			// deliberately kept, not debris.
			if strings.HasPrefix(name, ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !isTempName(name) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil // vanished mid-walk
		}
		if info.ModTime().After(cutoff) {
			return nil // young enough that a remux may still hold it open
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return nil // leave it for the next sweep rather than failing the pass
		}
		res.Removed++
		res.Bytes += info.Size()
		return nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// Usage totals every remux temp currently under root, regardless of age —
// for reporting beside the trash and staging sizes on Settings > Server.
// Unlike SweepOrphans this includes temps younger than MinOrphanAge: the
// point is "how much is sitting here right now", not "how much would the
// next sweep remove". A missing directory is not an error — it means
// nothing has been rewritten since the library was created.
func Usage(root string) (bytes int64, files int64, err error) {
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return filepath.SkipAll
			}
			if entry != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := entry.Name()
		if entry.IsDir() {
			if strings.HasPrefix(name, ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !isTempName(name) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil // vanished mid-walk
		}
		bytes += info.Size()
		files++
		return nil
	})
	if err != nil && os.IsNotExist(err) {
		return 0, 0, nil
	}
	return bytes, files, err
}

// isTempName reports whether name is one of our in-flight work files.
// Matching is by prefix only: os.CreateTemp appends a random component and
// the destination's real extension, neither of which is predictable.
func isTempName(name string) bool {
	for _, p := range TempPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	// Temps a pre-rename build may have left behind (TC-0181).
	for _, p := range cutover.LegacyTempPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}
