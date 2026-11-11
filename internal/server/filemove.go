package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/fsmove"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// Move statuses. "planned" is the only one the apply step acts on; the rest
// explain why a file is left where it is. The string values are shared
// verbatim with the organize action (organize.go aliases the common ones onto
// these), so the two actions can share one plan type and executor and the
// frontend's status-label map extends rather than forks. Two are move-only:
// wrong_kind and bad_dest.
const (
	movePlanned        = "planned"
	moveAlreadyInPlace = "already_in_place" // already at its target path
	moveDestExists     = "dest_exists"      // a different file occupies the target
	moveNoAccess       = "no_access"        // caller lacks write on the library
	moveOffline        = "offline"          // library path is not mounted
	moveNotWritable    = "not_writable"     // library mount is read-only
	moveWrongKind      = "wrong_kind"       // destination library can't hold this kind
	moveBadDest        = "bad_dest"         // dest_dir exists but is not a directory
	moveError          = "error"            // render/move failed (see reason)
)

// plannedMove is the plan (and preview) for one file: where it is, where it
// would go, and whether it can move there. It is the organize plan plus a
// destination library, so both actions share it — organize leaves ToLibrary
// empty, and omitempty keeps it out of the organize response shape.
type plannedMove struct {
	ID        string `json:"id"`
	From      string `json:"from"`                 // current path, relative to the source library
	To        string `json:"to,omitempty"`         // target path, relative to the destination library
	ToLibrary string `json:"to_library,omitempty"` // destination library id (empty = organize / same library)
	Status    string `json:"status"`               // one of the move* constants
	Reason    string `json:"reason,omitempty"`     // detail when Status == moveError
}

type moveSummaryResp struct {
	Count   int           `json:"count"`   // files in the (capped) selection
	Planned int           `json:"planned"` // how many would actually move
	Capped  bool          `json:"capped"`  // selection exceeded maxBatch
	Moves   []plannedMove `json:"moves"`
}

type moveResult struct {
	Requested int         `json:"requested"`
	Moved     int         `json:"moved"`
	Renamed   int         `json:"renamed"` // moves that landed on a suffixed name under on_conflict:"rename"
	Skipped   []batchItem `json:"skipped"`
	Failed    []batchItem `json:"failed"`
}

// applyMoves executes every "planned" move on disk and rewrites its index
// row, preserving the record id. It is the shared executor behind both the
// organize and the chosen-destination move actions; blocked files are
// reported as skipped, per-file failures without aborting the rest.
//
// byID resolves a move's source library (files may span libraries), and libOf
// resolves any library by id. Under onConflict "fail" a collision refuses
// (dest_exists); under "rename" it reserves a free suffixed name and reports
// how many landed on one via the returned renamed count.
// moveActionable reports whether a planned move is one the apply step
// carries out. Every other status is a reason the file stays put.
//
// Organize's to_inbox is a real move that is merely *reported* apart from
// planned, because "set aside for want of metadata" is a different thing to
// approve than "filed where the template says". The move action never
// produces it.
func moveActionable(status string) bool {
	return status == movePlanned || status == orgToInbox
}

func (s *Server) applyMoves(ctx context.Context, moves []plannedMove, byID map[string]db.File, libOf func(libID string) *config.Library, onConflict string) (moved, renamed int, skipped, failed []batchItem) {
	skipped = []batchItem{}
	failed = []batchItem{}
	for _, m := range moves {
		if !moveActionable(m.Status) {
			skipped = append(skipped, batchItem{Path: m.From, Reason: m.Status})
			continue
		}
		srcLib := libOf(byID[m.ID].Library)
		dstLib := srcLib
		if m.ToLibrary != "" {
			dstLib = libOf(m.ToLibrary)
		}
		if srcLib == nil || dstLib == nil {
			failed = append(failed, batchItem{Path: m.From, Reason: "unknown library"})
			continue
		}
		src := filepath.Join(srcLib.Path, filepath.FromSlash(m.From))

		// On-disk first, then re-stat, then the index row — the ordering is
		// deliberate (see deleteOne and MoveFileTo). finalRel is the path the
		// file actually landed at, which under "rename" may carry a suffix.
		finalRel := m.To
		if onConflict == "rename" {
			abs, err := fsmove.MoveReserved(src, dstLib.Path, m.To)
			if err != nil {
				failed = append(failed, batchItem{Path: m.From, Reason: err.Error()})
				continue
			}
			if rel, err := filepath.Rel(dstLib.Path, abs); err == nil {
				finalRel = filepath.ToSlash(rel)
			}
			if finalRel != m.To {
				renamed++
			}
		} else {
			dst := filepath.Join(dstLib.Path, filepath.FromSlash(m.To))
			if err := fsmove.Move(src, dst); err != nil {
				reason := err.Error()
				if errors.Is(err, fsmove.ErrDestExists) {
					reason = moveDestExists
				}
				failed = append(failed, batchItem{Path: m.From, Reason: reason})
				continue
			}
		}
		// Re-stat the destination for the authoritative size/mtime (a
		// cross-device copy resets them) before updating the index.
		abs := filepath.Join(dstLib.Path, filepath.FromSlash(finalRel))
		st, err := os.Stat(abs)
		if err != nil {
			failed = append(failed, batchItem{Path: m.From, Reason: "moved on disk but stat failed: " + err.Error()})
			continue
		}
		if err := s.store.MoveFileTo(ctx, dstLib.ID, m.ID, finalRel, st.Size(), st.ModTime().Unix()); err != nil {
			failed = append(failed, batchItem{Path: m.From, Reason: "moved on disk but index update failed: " + err.Error()})
			// The bytes moved and the record did not, so the index now points
			// at a path with nothing on it. That outlives the request and a
			// user has to be told which file it was.
			s.report(ctx, telemetry.Signal{
				Event: telemetry.EventMoveFailed, Library: dstLib.ID, FileID: m.ID,
				Path: finalRel, Detail: "moved on disk but the index was not updated", Err: err,
			})
			continue
		}
		moved++
	}
	return moved, renamed, skipped, failed
}

// cleanDestDir normalizes a caller-supplied destination directory. The
// rules are shared with the library inbox path, so they live in config;
// this wrapper only names the field for the error text.
func cleanDestDir(dir string) (string, error) {
	return config.CleanRelDir("dest_dir", dir)
}

// libMovable reports the library (for its path) and a move* status when files
// in it cannot be moved by this caller ("" when they can). It mirrors
// libDeletable, NOT libOrganizable: a chosen destination needs no structure
// template, so there is deliberately no no_structure gate here. Both the
// source and destination libraries of a move are gated through it.
func (s *Server) libMovable(ctx context.Context, id identity, libID string) (*config.Library, string) {
	lib, err := s.library(ctx, libID)
	if err != nil {
		return nil, moveNoAccess
	}
	if !id.canWrite(libID) {
		return lib, moveNoAccess
	}
	if err := config.CheckPathExists(lib.Path); err != nil {
		return lib, moveOffline
	}
	if !pathWritable(lib.Path) {
		return lib, moveNotWritable
	}
	return lib, ""
}

// buildMovePlan computes, for each file, its target path under destDir and
// whether it can move there — resolving each library's movability once and
// checking the destination on disk. destDir is already validated by
// cleanDestDir; toLibrary is "" for an intra-library move (each file stays in
// its own library) or a destination library id. It performs no mutation.
func (s *Server) buildMovePlan(ctx context.Context, id identity, files []db.File, destDir, toLibrary, onConflict string) []plannedMove {
	type libState struct {
		lib    *config.Library
		reason string // "" = movable
	}
	cache := map[string]libState{}
	resolve := func(libID string) libState {
		if st, ok := cache[libID]; ok {
			return st
		}
		lib, reason := s.libMovable(ctx, id, libID)
		st := libState{lib: lib, reason: reason}
		cache[libID] = st
		return st
	}

	moves := make([]plannedMove, 0, len(files))
	for _, f := range files {
		m := plannedMove{ID: f.ID, From: f.Path}

		src := resolve(f.Library)
		if src.reason != "" {
			m.Status = src.reason
			moves = append(moves, m)
			continue
		}
		destLibID := f.Library
		if toLibrary != "" {
			destLibID = toLibrary
		}
		dst := resolve(destLibID)
		if dst.reason != "" {
			m.Status = dst.reason
			moves = append(moves, m)
			continue
		}
		m.ToLibrary = dst.lib.ID

		// A cross-library move must land in a library whose type can hold this
		// file's kind, or its scan would never index it.
		if destLibID != f.Library &&
			!config.HasKind(config.KindsFor(dst.lib.Type), config.MediaType(f.Type)) {
			m.Status = moveWrongKind
			moves = append(moves, m)
			continue
		}

		// Containment: destDir is already clean, but safeJoin is the same
		// guard delete uses, and repointing a base or a schemaless doc could
		// still surprise us.
		destAbs, err := safeJoin(dst.lib.Path, destDir)
		if err != nil {
			m.Status = moveError
			m.Reason = err.Error()
			moves = append(moves, m)
			continue
		}
		if fi, err := os.Stat(destAbs); err == nil && !fi.IsDir() {
			m.Status = moveBadDest
			moves = append(moves, m)
			continue
		}

		targetRel := path.Join(destDir, path.Base(f.Path))
		m.To = targetRel
		targetAbs := filepath.Join(dst.lib.Path, filepath.FromSlash(targetRel))
		switch {
		case destLibID == f.Library && targetRel == f.Path:
			m.Status = moveAlreadyInPlace
		default:
			if _, err := os.Stat(targetAbs); err == nil && onConflict != "rename" {
				m.Status = moveDestExists
			} else {
				m.Status = movePlanned
			}
		}
		moves = append(moves, m)
	}
	return moves
}

// resolveMove decodes the move request envelope (selector plus dest_dir,
// to_library and on_conflict), validating the request-level inputs. code == 0
// on success. A malformed dest_dir or on_conflict is 400; an unknown
// to_library is 404 and one the caller cannot write is 403 — a whole-request
// failure, distinct from a per-file no_access.
func (s *Server) resolveMove(r *http.Request) (files []db.File, destDir, toLibrary, onConflict string, capped bool, code int, msg string) {
	var req struct {
		Selector   selector `json:"selector"`
		DestDir    string   `json:"dest_dir"`
		ToLibrary  string   `json:"to_library"`
		OnConflict string   `json:"on_conflict"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, "", "", "", false, http.StatusBadRequest, "invalid JSON body"
	}
	dd, err := cleanDestDir(req.DestDir)
	if err != nil {
		return nil, "", "", "", false, http.StatusBadRequest, err.Error()
	}
	oc := req.OnConflict
	if oc == "" {
		oc = "fail"
	}
	if oc != "fail" && oc != "rename" {
		return nil, "", "", "", false, http.StatusBadRequest, `on_conflict must be "fail" or "rename"`
	}
	ctx := r.Context()
	id := caller(r)
	if req.ToLibrary != "" {
		if _, err := s.library(ctx, req.ToLibrary); err != nil {
			return nil, "", "", "", false, http.StatusNotFound, "unknown destination library"
		}
		if !id.canWrite(req.ToLibrary) {
			return nil, "", "", "", false, http.StatusForbidden, "write access required for the destination library"
		}
	}
	files, capped, code, msg = s.filesForSelector(ctx, id, req.Selector)
	return files, dd, req.ToLibrary, oc, capped, code, msg
}

// handleMoveSummary previews where each selected file would move under the
// chosen destination directory, without touching the filesystem.
func (s *Server) handleMoveSummary(w http.ResponseWriter, r *http.Request) {
	files, destDir, toLibrary, onConflict, capped, code, msg := s.resolveMove(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	moves := s.buildMovePlan(r.Context(), caller(r), files, destDir, toLibrary, onConflict)
	planned := 0
	for _, m := range moves {
		if m.Status == movePlanned {
			planned++
		}
	}
	writeJSON(w, moveSummaryResp{
		Count:   len(files),
		Planned: planned,
		Capped:  capped,
		Moves:   moves,
	})
}

// handleMove moves every "planned" file into the chosen destination directory
// on disk and rewrites its index row (id preserved). Files already in place
// or blocked are reported as skipped; per-file failures without aborting the
// rest.
func (s *Server) handleMove(w http.ResponseWriter, r *http.Request) {
	files, destDir, toLibrary, onConflict, capped, code, msg := s.resolveMove(r)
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
	moves := s.buildMovePlan(ctx, id, files, destDir, toLibrary, onConflict)

	byID := make(map[string]db.File, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}
	libOf := s.libraryResolver(ctx)

	moved, renamed, skipped, failed := s.applyMoves(ctx, moves, byID, libOf, onConflict)
	writeJSON(w, moveResult{
		Requested: len(moves),
		Moved:     moved,
		Renamed:   renamed,
		Skipped:   skipped,
		Failed:    failed,
	})
}

// libraryResolver returns a memoizing lookup of a library by id, resolving
// each at most once (nil for an id that cannot be loaded). It backs the
// applyMoves executor, which may see files from several libraries.
func (s *Server) libraryResolver(ctx context.Context) func(libID string) *config.Library {
	libs := map[string]*config.Library{}
	return func(libID string) *config.Library {
		if l, ok := libs[libID]; ok {
			return l
		}
		l, err := s.library(ctx, libID)
		if err != nil {
			l = nil
		}
		libs[libID] = l
		return l
	}
}
