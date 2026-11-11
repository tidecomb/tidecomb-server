package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/layout"
)

// Organize move statuses. Organize shares its plan type (plannedMove) and its
// executor (applyMoves) with the chosen-destination move action, so all but
// one of its statuses are aliases of the move* values that own them
// (filemove.go). Only no_structure is organize-specific — a chosen
// destination needs no template.
const (
	orgNoStructure = "no_structure" // library has no structure template
	// orgToInbox is a planned move like orgPlanned, reported separately
	// because it means something different to the person approving it:
	// this file is not being filed, it is being set aside because its
	// metadata cannot say where it belongs. A preview that folded the two
	// together would hide a bulk relocation inside a routine tidy-up.
	orgToInbox = "to_inbox"
)

const (
	orgPlanned        = movePlanned
	orgAlreadyInPlace = moveAlreadyInPlace
	orgDestExists     = moveDestExists
	orgNoAccess       = moveNoAccess
	orgOffline        = moveOffline
	orgNotWritable    = moveNotWritable
	orgError          = moveError
)

type organizeSummaryResp struct {
	Count   int           `json:"count"`   // files in the (capped) selection
	Planned int           `json:"planned"` // how many would actually move
	Capped  bool          `json:"capped"`  // selection exceeded maxBatch
	Moves   []plannedMove `json:"moves"`
}

type organizeResult struct {
	Requested int         `json:"requested"`
	Moved     int         `json:"moved"`
	Skipped   []batchItem `json:"skipped"`
	Failed    []batchItem `json:"failed"`
}

// handleOrganizeSummary previews where each selected file would move under
// its library's structure template, without touching the filesystem.
func (s *Server) handleOrganizeSummary(w http.ResponseWriter, r *http.Request) {
	files, capped, code, msg := s.resolveOrganize(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	moves := s.buildOrganizePlan(r.Context(), caller(r), files)
	planned := 0
	for _, m := range moves {
		if moveActionable(m.Status) {
			planned++
		}
	}
	writeJSON(w, organizeSummaryResp{
		Count:   len(files),
		Planned: planned,
		Capped:  capped,
		Moves:   moves,
	})
}

// handleOrganize moves every "planned" file into its target path on disk
// and updates the stored path. Files that are already in place or blocked
// are reported as skipped; per-file move failures are reported without
// aborting the rest.
func (s *Server) handleOrganize(w http.ResponseWriter, r *http.Request) {
	files, capped, code, msg := s.resolveOrganize(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	if capped {
		jsonError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("selection too large (over %d files) — narrow the filter", maxBatch))
		return
	}
	ctx := r.Context()
	id := caller(r)
	moves := s.buildOrganizePlan(ctx, id, files)

	byID := make(map[string]db.File, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}
	libOf := s.libraryResolver(ctx)

	// Organize is a same-library move that never renames on collision — it
	// refuses ("fail"), and so ignores the renamed count (always 0).
	moved, _, skipped, failed := s.applyMoves(ctx, moves, byID, libOf, "fail")
	writeJSON(w, organizeResult{
		Requested: len(moves),
		Moved:     moved,
		Skipped:   skipped,
		Failed:    failed,
	})
}

// resolveOrganize decodes a bare {"selector": …} body and resolves it.
// Actions carrying more than a selector decode their own body and call
// filesForSelector directly.
func (s *Server) resolveOrganize(r *http.Request) (files []db.File, capped bool, code int, msg string) {
	var req struct {
		Selector selector `json:"selector"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, false, http.StatusBadRequest, "invalid JSON body"
	}
	return s.filesForSelector(r.Context(), caller(r), req.Selector)
}

// filesForSelector scopes a selector to the caller's readable libraries and
// loads the full documents (capped at maxBatch+1 so overflow is
// detectable). code == 0 on success.
func (s *Server) filesForSelector(ctx context.Context, id identity, sel selector) (files []db.File, capped bool, code int, msg string) {
	where, args, code, msg := s.scopedFilter(ctx, id, sel)
	if code != 0 {
		return nil, false, code, msg
	}
	files, err := s.store.SearchFiles(ctx, where, args, "", maxBatch+1, 0)
	if err != nil {
		return nil, false, http.StatusInternalServerError, "internal error"
	}
	if len(files) > maxBatch {
		return files[:maxBatch], true, 0, ""
	}
	return files, false, 0, ""
}

// buildOrganizePlan computes, for each file, its target path and whether
// it can move there — resolving each library's organizability once and
// checking the destination on disk. It performs no mutation.
func (s *Server) buildOrganizePlan(ctx context.Context, id identity, files []db.File) []plannedMove {
	type libState struct {
		lib    *config.Library
		reason string // "" = organizable
	}
	cache := map[string]libState{}
	resolve := func(libID string) libState {
		if st, ok := cache[libID]; ok {
			return st
		}
		lib, reason := s.libOrganizable(ctx, id, libID)
		st := libState{lib: lib, reason: reason}
		cache[libID] = st
		return st
	}

	moves := make([]plannedMove, 0, len(files))
	for _, f := range files {
		m := plannedMove{ID: f.ID, From: f.Path}
		st := resolve(f.Library)
		if st.reason != "" {
			m.Status = st.reason
			moves = append(moves, m)
			continue
		}
		// Placement is shared with the upload commit, so a file whose
		// metadata cannot fill the template goes to the library's inbox
		// here too, rather than to an "Unknown Year" directory that looks
		// exactly like a deliberate one. Organize is the second half of
		// that arrangement: the inbox is where you fix the metadata, and
		// organize is what then moves the file out of it.
		//
		// forUpload is false: "Uploads land in: the inbox, always" governs
		// where a new upload session lands, not where an already-indexed
		// file belongs once organize looks at it. Honoring it here would
		// make organize a permanent no-op for any library with that
		// setting, which defeats the setting's own point — land in the
		// inbox, fix the metadata, then organize out.
		rel, viaInbox, err := placeRel(*st.lib, fieldsFromFile(f), "", false)
		if err != nil {
			m.Status = orgError
			m.Reason = err.Error()
			moves = append(moves, m)
			continue
		}
		m.To = rel
		switch {
		case rel == f.Path:
			// Includes a file already sitting in the inbox and still
			// untagged, which is what keeps this stable: organize can be
			// run repeatedly without shuffling the same files around.
			m.Status = orgAlreadyInPlace
		case viaInbox:
			dst := filepath.Join(st.lib.Path, filepath.FromSlash(rel))
			if _, err := os.Stat(dst); err == nil {
				m.Status = orgDestExists
			} else {
				m.Status = orgToInbox
			}
		default:
			dst := filepath.Join(st.lib.Path, filepath.FromSlash(rel))
			if _, err := os.Stat(dst); err == nil {
				m.Status = orgDestExists
			} else {
				m.Status = orgPlanned
			}
		}
		moves = append(moves, m)
	}
	return moves
}

// libOrganizable reports the library (for its path/structure) and a
// machine reason when files in it cannot be organized by this caller.
// reason == "" means files here can be moved.
func (s *Server) libOrganizable(ctx context.Context, id identity, libID string) (*config.Library, string) {
	lib, err := s.library(ctx, libID)
	if err != nil {
		return nil, orgNoAccess
	}
	if !id.canWrite(libID) {
		return lib, orgNoAccess
	}
	if lib.Structure == "" {
		return lib, orgNoStructure
	}
	if err := config.CheckPathExists(lib.Path); err != nil {
		return lib, orgOffline
	}
	if !pathWritable(lib.Path) {
		return lib, orgNotWritable
	}
	return lib, ""
}

// fieldsFromFile maps a stored document to the template inputs. Rating
// defaults to unrated (-1) and Track to none (0), matching layout's
// conventions; Track lives in the audio subdocument. Base/Ext come from
// the file's current name so a {filename} template keeps it verbatim.
func fieldsFromFile(f db.File) layout.Fields {
	ext := filepath.Ext(f.Path)
	fl := layout.Fields{
		Title:         f.Title,
		Artist:        f.Artist,
		Album:         f.Album,
		AlbumArtist:   f.AlbumArtist,
		Genre:         f.Genre,
		Comment:       f.Comment,
		Date:          f.Date,
		CatalogNumber: f.CatalogNumber,
		Rating:        -1,
		Base:          strings.TrimSuffix(filepath.Base(f.Path), ext),
		Ext:           ext,
	}
	if f.Rating != nil {
		fl.Rating = *f.Rating
	}
	if f.Audio != nil {
		fl.Track = f.Audio.Track
	}
	return fl
}
