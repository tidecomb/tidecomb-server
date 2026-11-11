package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/fsmove"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
)

// cleanBaseName validates and normalizes a caller-supplied new filename for a
// rename. A rename stays in the file's own directory and only changes the
// basename, so the name must be exactly one path segment: it rejects an empty
// or whitespace-only name, any "/" (that would be a directory move — the Move
// action's job), any ".." segment, and any dot-prefixed name.
//
// The dot-prefix rule is the load-bearing one, shared with cleanDestDir: the
// scan walk skips dot-prefixed entries, so a file renamed to ".foo" would
// vanish from the index on the next scan (and a dotfile under .mm-trash keeps
// its csig, which reconcileMoves would rewrite onto a live record). Pure and
// DB-free, in the spirit of search.BuildWhere; unit-tested as such.
func cleanBaseName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("name must not be empty")
	}
	if strings.ContainsRune(name, '/') || strings.ContainsRune(name, os.PathSeparator) {
		return "", fmt.Errorf("name must be a bare filename, not a path (move to a folder to relocate): %q", name)
	}
	if name == "." || name == ".." {
		return "", fmt.Errorf("invalid name: %q", name)
	}
	if strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("name must not start with a dot (the scan walk skips dot-prefixed files): %q", name)
	}
	return name, nil
}

// handleFileRename renames one file in place — a single-file move within its
// own directory that changes only the basename, preserving the record id (and
// thus its rating, tags, and collection membership). Like handleFileDelete it
// is strict and single-file, reporting real HTTP status codes rather than a
// per-file tally: a deliberate rename that is blocked must fail loudly.
//
// The extension is editable but validated: the new extension must map to a
// known media kind (scan.KindForExt) that the library can hold, so a rename can
// fix a wrong extension but cannot silently drop a file out of the index. A
// collision (on disk or in the index) is refused, never auto-suffixed — the
// opposite of the move action's on_conflict:"rename", and intentionally so.
func (s *Server) handleFileRename(w http.ResponseWriter, r *http.Request) {
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	// fileByID gates on read access only, and 404s rather than 403s so ids
	// cannot be probed for existence. The write gate is separate.
	if !caller(r).canWrite(f.Library) {
		jsonError(w, http.StatusForbidden, "write access required")
		return
	}
	ctx := r.Context()
	lib, err := s.library(ctx, f.Library)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if err := config.CheckPathExists(lib.Path); err != nil {
		jsonError(w, http.StatusConflict, "library is offline: mount it to rename files")
		return
	}
	if !pathWritable(lib.Path) {
		jsonError(w, http.StatusConflict,
			"library is not writable by the server: mount it read-write to rename files")
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	newName, err := cleanBaseName(req.Name)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}

	// The new extension must name a media kind this library can hold, or its
	// next scan would never index the file. A same-extension rename always
	// passes this.
	kind, ok := scan.KindForExt(newName)
	if !ok {
		jsonError(w, http.StatusBadRequest,
			"unknown media extension: the new name must keep a recognized media file extension")
		return
	}
	if !config.HasKind(config.KindsFor(lib.Type), kind) {
		jsonError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("this library (%s) cannot hold a %s file", lib.Type, kind))
		return
	}

	newPath := path.Join(path.Dir(f.Path), newName)
	if newPath == f.Path {
		// A no-op rename is not an error; return the unchanged record.
		writeJSON(w, f)
		return
	}

	// Collision check — a required part of validation. A deliberate rename
	// fails loudly on any conflict rather than clobbering or auto-suffixing.
	dst, err := safeJoin(lib.Path, newPath)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := os.Stat(dst); err == nil {
		jsonError(w, http.StatusConflict, "a file with that name already exists in this folder")
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		s.internalError(w, err)
		return
	}
	// Also refuse an index row already at that path, even if its bytes are
	// gone: MoveFileTo would otherwise silently delete that stale row to free
	// UNIQUE(library, path), which is right for an automated move but wrong for
	// a deliberate rename.
	if occupant, exists, err := s.store.FileIDByPath(ctx, f.Library, newPath); err != nil {
		s.internalError(w, err)
		return
	} else if exists && occupant != f.ID {
		jsonError(w, http.StatusConflict, "a file with that name already exists in this folder")
		return
	}

	// On-disk first, then re-stat, then the index row — the deliberate
	// ordering shared with applyMoves and deleteOne. csig is left untouched
	// (the bytes are identical), so future move-detection still works.
	src, err := safeJoin(lib.Path, f.Path)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := fsmove.Move(src, dst); err != nil {
		if errors.Is(err, fsmove.ErrDestExists) {
			jsonError(w, http.StatusConflict, "a file with that name already exists in this folder")
			return
		}
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	st, err := os.Stat(dst)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "renamed on disk but stat failed: "+err.Error())
		return
	}
	if err := s.store.MoveFileTo(ctx, f.Library, f.ID, newPath, st.Size(), st.ModTime().Unix()); err != nil {
		jsonError(w, http.StatusInternalServerError, "renamed on disk but index update failed: "+err.Error())
		return
	}

	// Return the refreshed record so the detail page and results row reflect
	// the new path (and title, if it was derived from the filename) live.
	results, _, err := search.Run(ctx, s.store, search.Query{ID: f.ID})
	if err == nil && len(results) > 0 {
		writeJSON(w, results[0])
		return
	}
	writeJSON(w, f)
}
