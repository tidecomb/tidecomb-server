package config

import (
	"path/filepath"
	"strings"
)

// LibraryForPath finds the library holding an absolute filesystem path and
// returns it along with the path made library-relative, in slash form — the
// shape stored in files.path.
//
// It exists for tools that work on the filesystem rather than the index and
// therefore speak absolute paths (internal/similar drives czkawka, which
// walks directories itself). Everywhere else the library is already known,
// so a plain filepath.Rel against its base is enough and this is not needed.
//
// The longest matching base wins, so a library nested inside another claims
// its own files rather than being swallowed by the parent.
func LibraryForPath(libs []Library, abs string) (Library, string, bool) {
	var best Library
	var bestRel string
	found := false
	for _, lib := range libs {
		if lib.Path == "" {
			continue
		}
		rel, ok := relWithin(lib.Path, abs)
		if !ok {
			continue
		}
		if !found || len(lib.Path) > len(best.Path) {
			best, bestRel, found = lib, rel, true
		}
	}
	return best, bestRel, found
}

// relWithin returns abs relative to base, reporting false when abs is not
// inside base. The ".." check is what makes this a containment test and not
// just a string prefix: /media/photos-old must not read as being inside
// /media/photos.
func relWithin(base, abs string) (string, bool) {
	rel, err := filepath.Rel(base, abs)
	if err != nil {
		return "", false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}
