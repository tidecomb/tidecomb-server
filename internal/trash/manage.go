package trash

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/fsmove"
)

// maxWalk bounds the listing walk. A trash holding more files than this is
// already past the point where a flat list is the right UI, and the ceiling
// keeps a pathological directory from stalling a request. Count and Bytes
// are then a floor rather than a total, which Truncated already signals.
const maxWalk = 50000

// Entry is one file in a library's trash.
type Entry struct {
	// Path is relative to the trash root, so it is also the
	// library-relative path the file was deleted from — modulo the numeric
	// suffix Reserve applies on a collision.
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"` // unix seconds
}

// Listing is what a trash holds: a page of entries plus totals over the
// whole of it, so a caller can report the space in use without fetching
// every entry.
type Listing struct {
	Entries   []Entry `json:"entries"`
	Count     int     `json:"count"`
	Bytes     int64   `json:"bytes"`
	Truncated bool    `json:"truncated"` // Count > len(Entries)
}

// Root is a library's trash directory.
func Root(libRoot string) string { return filepath.Join(libRoot, Dir) }

// List reports what is in libRoot's trash, newest first, returning at most
// limit entries — pass a limit of zero or less for the totals alone.
//
// A library that has never had a delete has no trash directory, which is an
// empty listing rather than an error.
//
// This is the one place that deliberately walks the trash, and it must stay
// that way. The scan walk skips dot-prefixed directories
// (internal/scan/scan.go), and that skip is the only thing keeping trashed
// files out of the index: a trashed file keeps its old csig, so indexing one
// would make reconcileMoves match it against its own replacement and rewrite
// that record onto the trash path. Nothing here may ever feed the index.
func List(libRoot string, limit int) (Listing, error) {
	root := Root(libRoot)
	out := Listing{Entries: []Entry{}}

	if _, err := os.Stat(root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return out, err
	}

	all := []Entry{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// A directory that vanished mid-walk (a concurrent empty) is
			// not a reason to fail the listing.
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		if len(all) >= maxWalk {
			return fs.SkipAll
		}
		info, err := d.Info()
		if err != nil {
			// Same: the file was removed between the read and the stat.
			return nil //nolint:nilerr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		all = append(all, Entry{
			Path:  filepath.ToSlash(rel),
			Size:  info.Size(),
			MTime: info.ModTime().Unix(),
		})
		return nil
	})
	if err != nil {
		return out, err
	}

	// Newest first — the file just deleted is the one a user looks for.
	// Path breaks ties so the order is stable across requests.
	sort.Slice(all, func(i, j int) bool {
		if all[i].MTime != all[j].MTime {
			return all[i].MTime > all[j].MTime
		}
		return all[i].Path < all[j].Path
	})

	for _, e := range all {
		out.Bytes += e.Size
	}
	out.Count = len(all)
	if limit > 0 {
		out.Entries = all[:min(limit, len(all))]
	}
	out.Truncated = out.Count > len(out.Entries)
	return out, nil
}

// ErrOutsideTrash means a trash-relative path did not stay inside the trash.
//
// It is separate from ErrEscapes, which is about the library root: these
// paths come from a client working off a listing, and the message ends up
// in front of a user beside the path it names, so it has to say which
// boundary was crossed.
var ErrOutsideTrash = errors.New("path is outside the trash")

// Resolve turns a trash-relative slash path into an absolute one, refusing
// anything that escapes the trash root.
//
// It mirrors Rel's containment check in the other direction, and exists for
// the same reason safeJoin does in internal/server: these paths come from a
// client, and the blast radius of a delete that escapes is the library
// itself. The trash root is refused too — emptying is Empty's job, and a
// caller that reaches it through a relative path has lost track of what it
// is deleting.
func Resolve(libRoot, rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) {
		return "", ErrOutsideTrash
	}
	root := Root(libRoot)
	abs := filepath.Join(root, filepath.FromSlash(rel))
	within, err := filepath.Rel(root, abs)
	if err != nil {
		return "", err
	}
	if within == "." || within == ".." || strings.HasPrefix(within, ".."+string(filepath.Separator)) {
		return "", ErrOutsideTrash
	}
	return abs, nil
}

// Remove destroys one trashed file and reports the bytes it freed.
//
// There is no index row behind a trashed file, so this is the whole of the
// deletion — and it is permanent: the trash is where recovery already
// happened.
//
// A path that is no longer there is an error rather than a silent success:
// the caller is working from a listing, and a stale one is worth saying so.
func Remove(libRoot, rel string) (int64, error) {
	abs, err := Resolve(libRoot, rel)
	if err != nil {
		return 0, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, fmt.Errorf("no longer in the trash: %s", rel)
		}
		return 0, err
	}
	if st.IsDir() {
		return 0, fmt.Errorf("not a file: %s", rel)
	}
	if err := os.Remove(abs); err != nil {
		return 0, err
	}
	// The trash mirrors library paths, so removing every file in a branch
	// otherwise leaves the empty skeleton of it behind forever.
	pruneEmpty(Root(libRoot), filepath.Dir(abs))
	return st.Size(), nil
}

// Restore moves one trashed file back to the library path it mirrors and
// returns where it landed, library-relative. A name already taken gets a
// numeric suffix, so nothing in the library is ever overwritten, and a folder
// that has since gone is recreated.
//
// The file's bytes and mtime are left alone (except across filesystems, where
// fsmove has to copy). The index is the caller's business.
func Restore(libRoot, rel string) (string, error) {
	abs, err := Resolve(libRoot, rel)
	if err != nil {
		return "", err
	}
	st, err := os.Lstat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("no longer in the trash: %s", rel)
		}
		return "", err
	}
	if st.IsDir() {
		return "", fmt.Errorf("not a file: %s", rel)
	}
	within, err := filepath.Rel(Root(libRoot), abs)
	if err != nil {
		return "", err
	}
	// The destination must be somewhere a library file may live: not back
	// inside the trash, and not in upload staging.
	if _, err := Rel(libRoot, filepath.Join(libRoot, within)); err != nil {
		return "", err
	}
	dst, err := fsmove.MoveReserved(abs, libRoot, filepath.ToSlash(within))
	if err != nil {
		return "", err
	}
	pruneEmpty(Root(libRoot), filepath.Dir(abs))
	out, err := filepath.Rel(libRoot, dst)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(out), nil
}

// Empty destroys everything in libRoot's trash and reports what it held.
//
// The totals are measured just before the removal, so a delete landing in
// between is counted but not destroyed (or destroyed but not counted). That
// is a reporting skew of one file on a display number, which is not worth a
// lock over an operation whose expensive part is the unlink.
//
// The directory itself goes; Reserve recreates it on the next delete.
func Empty(libRoot string) (Listing, error) {
	held, err := List(libRoot, 0)
	if err != nil {
		return Listing{}, err
	}
	if err := os.RemoveAll(Root(libRoot)); err != nil {
		return Listing{}, err
	}
	return held, nil
}

// pruneEmpty removes dir and its now-empty parents, stopping at (and
// keeping) root. os.Remove fails on a non-empty directory, which is exactly
// the stop condition.
func pruneEmpty(root, dir string) {
	for strings.HasPrefix(dir, root+string(filepath.Separator)) {
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}
