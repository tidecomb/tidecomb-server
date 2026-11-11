package similarreport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/similar"
)

// ErrNoLibraries is returned by Libraries when no library can hold the
// kind — a state of the server, not a failure to read it.
var ErrNoLibraries = errors.New("no libraries hold")

// HoldsKind reports whether a library's type can hold files of kind. It
// goes through config.KindsFor so a mixed library is included — the library
// type bounds what is indexed, it is not the file's kind, and comparing the
// two directly is the mistake that makes mixed libraries silently invisible.
func HoldsKind(lib config.Library, kind string) bool {
	for _, k := range config.KindsFor(lib.Type) {
		if string(k) == kind {
			return true
		}
	}
	return false
}

// Libraries returns every library that can hold kind. A run always covers
// all of them: with one shared report per kind, a narrowed run would
// silently replace everyone's report with a subset.
func Libraries(ctx context.Context, store *db.Store, kind string) ([]config.Library, error) {
	all, err := store.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}
	var libs []config.Library
	for _, lib := range all {
		if HoldsKind(lib, kind) {
			libs = append(libs, lib)
		}
	}
	if len(libs) == 0 {
		return nil, fmt.Errorf("%w %s files", ErrNoLibraries, kind)
	}
	return libs, nil
}

// Online splits libs into those whose base path is mounted and those that
// are not. Same offline rule as a scan: a missing base path is a skip, not a
// failure, so one unplugged drive cannot stop a run across every other
// library. The CLI and the server's similar job both go through this.
func Online(libs []config.Library) (online, offline []config.Library) {
	for _, lib := range libs {
		if info, err := os.Stat(lib.Path); err != nil || !info.IsDir() {
			offline = append(offline, lib)
			continue
		}
		online = append(online, lib)
	}
	return online, offline
}

// Resolve rejoins the provider's absolute paths to the index, turning each
// into a library id, a library-relative path and a record id, once, at
// write time — so the stored report never holds an absolute path and the
// read path never maps one.
//
// libs are the libraries the run covered. A path is matched against each
// library's base as registered first, then against the base with symlinks
// resolved: czkawka reports canonical paths, so a library registered through
// a symlink (macOS's /tmp → /private/tmp, a share mounted via a link) comes
// back under a prefix nobody supplied. Without the second try every member
// of such a library is dropped as unindexed and the run silently finds
// nothing — found by the similar-media item's stage 2 end-to-end run.
//
// Files the index does not know are dropped and counted in Unindexed, and
// a group left with fewer than two members is dropped and counted in
// DroppedGroups. CreatedAt, CreatedBy and Params are the caller's to fill.
func Resolve(ctx context.Context, store *db.Store, libs []config.Library, kind string, groups []similar.Group) (*Report, error) {
	rep := &Report{Version: Version, Kind: kind, Libraries: make([]string, len(libs)), Groups: []Group{}}
	for i, lib := range libs {
		rep.Libraries[i] = lib.ID
	}

	// Collect every path per library first, so the id lookup is one batched
	// query per library rather than one per file.
	type located struct {
		lib string
		rel string
	}
	canon := make([]config.Library, 0, len(libs))
	for _, lib := range libs {
		if real, err := filepath.EvalSymlinks(lib.Path); err == nil && real != filepath.Clean(lib.Path) {
			c := lib
			c.Path = real
			canon = append(canon, c)
		}
	}
	locate := func(p string) (config.Library, string, bool) {
		if lib, rel, ok := config.LibraryForPath(libs, p); ok {
			return lib, rel, true
		}
		return config.LibraryForPath(canon, p)
	}

	where := make(map[string]located)         // absolute path -> library + relative
	byLib := make(map[string]map[string]bool) // library -> set of relative paths
	for _, g := range groups {
		for _, f := range g.Files {
			lib, rel, ok := locate(f.Path)
			if !ok {
				continue
			}
			where[f.Path] = located{lib: lib.ID, rel: rel}
			if byLib[lib.ID] == nil {
				byLib[lib.ID] = map[string]bool{}
			}
			byLib[lib.ID][rel] = true
		}
	}

	ids := make(map[string]map[string]string, len(byLib)) // library -> rel -> id
	for libID, set := range byLib {
		paths := make([]string, 0, len(set))
		for p := range set {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		found, err := store.FileIDsByPaths(ctx, libID, paths)
		if err != nil {
			return nil, err
		}
		ids[libID] = found
	}

	for _, g := range groups {
		members := make([]Member, 0, len(g.Files))
		for _, f := range g.Files {
			loc, ok := where[f.Path]
			if !ok {
				rep.Unindexed++
				continue
			}
			id, indexed := ids[loc.lib][loc.rel]
			if !indexed {
				rep.Unindexed++
				continue
			}
			m := Member{ID: id, Library: loc.lib, RelPath: loc.rel, Found: f}
			if kind == similar.KindPhoto {
				score := f.Difference
				m.Score = &score
			}
			members = append(members, m)
		}
		// Dropping unindexed members can leave a group of one, which is no
		// longer a comparison worth showing.
		if len(members) < 2 {
			if len(members) > 0 {
				rep.DroppedGroups++
			}
			continue
		}
		rep.Groups = append(rep.Groups, Group{Members: members})
	}
	return rep, nil
}
