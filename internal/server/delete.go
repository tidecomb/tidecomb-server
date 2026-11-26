package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// Delete statuses. "planned" is the only one the apply step acts on; the
// rest explain why a file is left alone.
const (
	delPlanned        = "planned"
	delNoAccess       = "no_access"       // caller lacks write on the library
	delOffline        = "offline"         // library path is not mounted
	delNotWritable    = "not_writable"    // library mount is read-only
	delAlreadyTrashed = "already_trashed" // record already points into the trash
	delError          = "error"           // resolve/move failed (see reason)
)

// deleteItem is the plan (and preview) for one file.
type deleteItem struct {
	ID      string `json:"id"`
	Path    string `json:"path"` // relative to the library
	Size    int64  `json:"size"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Missing bool   `json:"missing,omitempty"` // no file on disk; the record is still purged
}

type deleteSummaryResp struct {
	Count   int          `json:"count"`   // files in the (capped) selection
	Planned int          `json:"planned"` // how many would actually be deleted
	Bytes   int64        `json:"bytes"`   // total size of the planned files
	Capped  bool         `json:"capped"`  // selection exceeded maxBatch
	Items   []deleteItem `json:"items"`
}

type deleteResult struct {
	Requested int         `json:"requested"`
	Deleted   int         `json:"deleted"`
	Permanent bool        `json:"permanent"`
	Skipped   []batchItem `json:"skipped"`
	Failed    []batchItem `json:"failed"`
}

// deleteOne is the single destructive act behind all three delete
// endpoints. It takes the file off disk — into <library>/.tc-trash
// mirroring its library-relative path, or unlinked when permanent — and
// then removes its index row, its collection membership and its recorded
// diagnostics. dest is the library-relative trash path, empty when the
// delete was permanent or the file was already gone.
//
// The caller has already established write access, that the library is
// mounted, and that its root is writable.
//
// Order is on-disk first, then the database, and the asymmetry is the
// whole reason:
//
//   - File moved, row delete fails: the index points at a path that no
//     longer exists. The trash is never walked, so the next scan finds the
//     file missing and PurgeStale removes the row. Degraded, visible,
//     self-healing.
//   - Row deleted, move fails: the file is still on disk but unindexed, and
//     its record id — which is where collection membership lives, since
//     collection_items has no foreign key — is destroyed for a file that
//     still exists. The next scan re-adds it under a fresh id, so it
//     silently drops out of every collection. Unrecoverable.
//
// So the recoverable failure is the one made possible.
func (s *Server) deleteOne(ctx context.Context, lib *config.Library, id, rel string, permanent bool) (string, error) {
	abs, err := safeJoin(lib.Path, rel)
	if err != nil {
		return "", err
	}

	var dest string
	if permanent {
		// A record whose file is already gone is exactly what a purge is
		// for, so "no such file" is not a failure.
		if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	} else if _, err := os.Stat(abs); errors.Is(err, os.ErrNotExist) {
		// Nothing to move; fall through to the record purge.
	} else {
		dest, err = trash.Retire(lib.Path, abs)
		if err != nil {
			return "", err
		}
	}

	if _, err := s.store.DeleteFile(ctx, lib.ID, id); err != nil {
		return dest, fmt.Errorf("removed from disk but index update failed: %w", err)
	}
	return dest, nil
}

// safeJoin resolves a library-relative path against its base, refusing one
// that escapes it.
//
// absPath does the same join without the check, which is tolerable for
// reads; a delete's blast radius is not. Stored paths come from
// filepath.Rel and cannot contain "..", but PutFile is public, the document
// is schemaless, and repointing a library's base leaves records that no
// longer relate to it.
func safeJoin(base, rel string) (string, error) {
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: %s", trash.ErrEscapes, rel)
	}
	abs := filepath.Join(base, filepath.FromSlash(rel))
	within, err := filepath.Rel(base, abs)
	if err != nil {
		return "", err
	}
	if within == ".." || strings.HasPrefix(within, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s", trash.ErrEscapes, rel)
	}
	return abs, nil
}

// libDeletable reports the library and a del* status explaining why files
// in it cannot be deleted ("" when they can). It mirrors libOrganizable
// without the structure requirement: deleting needs write access and a
// live, writable mount, nothing more.
//
// Offline blocks a permanent delete too. On an unmounted library the unlink
// returns "no such file", which deleteOne cannot distinguish from "already
// gone", so it would purge the index row for a file sitting safely on a
// disconnected drive — the worst outcome this feature can produce.
func (s *Server) libDeletable(ctx context.Context, id identity, libID string) (*config.Library, string) {
	lib, err := s.library(ctx, libID)
	if err != nil {
		return nil, delNoAccess
	}
	if !id.canWrite(libID) {
		return lib, delNoAccess
	}
	if err := config.CheckPathExists(lib.Path); err != nil {
		return lib, delOffline
	}
	if !pathWritable(lib.Path) {
		return lib, delNotWritable
	}
	return lib, ""
}

// buildDeletePlan computes, for each file, whether it can be deleted,
// resolving each library once. It performs no mutation.
func (s *Server) buildDeletePlan(ctx context.Context, id identity, files []db.File) []deleteItem {
	type libState struct {
		lib    *config.Library
		reason string // "" = deletable
	}
	cache := map[string]libState{}
	resolve := func(libID string) libState {
		if st, ok := cache[libID]; ok {
			return st
		}
		lib, reason := s.libDeletable(ctx, id, libID)
		st := libState{lib: lib, reason: reason}
		cache[libID] = st
		return st
	}

	items := make([]deleteItem, 0, len(files))
	for _, f := range files {
		it := deleteItem{ID: f.ID, Path: f.Path, Size: f.Size}
		st := resolve(f.Library)
		if st.reason != "" {
			it.Status = st.reason
			items = append(items, it)
			continue
		}
		abs, err := safeJoin(st.lib.Path, f.Path)
		if err != nil {
			it.Status = delError
			it.Reason = err.Error()
			items = append(items, it)
			continue
		}
		// These endpoints operate on indexed files, and the trash is never
		// indexed, so a record pointing into it is a bug rather than a
		// request. Refusing also stops .tc-trash/.tc-trash from nesting.
		if _, err := trash.Rel(st.lib.Path, abs); errors.Is(err, trash.ErrAlreadyTrashed) {
			it.Status = delAlreadyTrashed
			items = append(items, it)
			continue
		}
		if _, err := os.Stat(abs); errors.Is(err, os.ErrNotExist) {
			it.Missing = true
		}
		it.Status = delPlanned
		items = append(items, it)
	}
	return items
}

// handleDeleteSummary previews which selected files would be deleted,
// without touching the filesystem.
func (s *Server) handleDeleteSummary(w http.ResponseWriter, r *http.Request) {
	files, capped, code, msg := s.resolveOrganize(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	items := s.buildDeletePlan(r.Context(), caller(r), files)
	planned, bytes := 0, int64(0)
	for _, it := range items {
		if it.Status == delPlanned {
			planned++
			bytes += it.Size
		}
	}
	writeJSON(w, deleteSummaryResp{
		Count:   len(files),
		Planned: planned,
		Bytes:   bytes,
		Capped:  capped,
		Items:   items,
	})
}

// handleDelete moves every "planned" file to its library's trash (or
// unlinks it when permanent) and removes its record. Blocked files are
// reported as skipped; per-file failures are reported without aborting the
// rest.
func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Selector  selector `json:"selector"`
		Permanent bool     `json:"permanent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	ctx := r.Context()
	id := caller(r)
	files, capped, code, msg := s.filesForSelector(ctx, id, req.Selector)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	// Refuse before destroying anything. The cap is not relaxed for a
	// permanent delete — if anything that one deserves a lower ceiling.
	if capped {
		jsonError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("selection too large (over %d files) — narrow the filter", maxBatch))
		return
	}

	items := s.buildDeletePlan(ctx, id, files)
	byID := make(map[string]db.File, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}
	libs := map[string]*config.Library{}
	libOf := func(libID string) *config.Library {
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

	res := deleteResult{
		Requested: len(items), Permanent: req.Permanent,
		Skipped: []batchItem{}, Failed: []batchItem{},
	}
	// Libraries whose trash this request added to, re-measured once each
	// before responding (not per file), so a client that refetches the
	// library list on the 200 sees the new size.
	trashed := map[string]*config.Library{}
	for _, it := range items {
		if it.Status != delPlanned {
			res.Skipped = append(res.Skipped, batchItem{Path: it.Path, Reason: it.Status})
			continue
		}
		lib := libOf(byID[it.ID].Library)
		if lib == nil {
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: "unknown library"})
			continue
		}
		dest, err := s.deleteOne(ctx, lib, it.ID, it.Path, req.Permanent)
		if dest != "" {
			trashed[lib.ID] = lib
		}
		if err != nil {
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: err.Error()})
			continue
		}
		res.Deleted++
	}
	for _, lib := range trashed {
		s.recordTrash(ctx, lib)
	}
	writeJSON(w, res)
}

// handleFileDelete removes one file, reporting real status codes rather
// than a per-file tally: a single deliberate delete that was blocked must
// fail loudly, not return 200 with a list a caller might ignore.
func (s *Server) handleFileDelete(w http.ResponseWriter, r *http.Request) {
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
	lib, err := s.library(r.Context(), f.Library)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if err := config.CheckPathExists(lib.Path); err != nil {
		jsonError(w, http.StatusConflict, "library is offline: mount it to delete files")
		return
	}
	if !pathWritable(lib.Path) {
		jsonError(w, http.StatusConflict,
			"library is not writable by the server: mount it read-write to delete files")
		return
	}
	// Only the literal "1" — a destructive flag must not be truthy-coerced.
	permanent := r.URL.Query().Get("permanent") == "1"

	dest, err := s.deleteOne(r.Context(), lib, f.ID, f.Path, permanent)
	if dest != "" {
		s.recordTrash(r.Context(), lib)
	}
	if err != nil {
		if dest != "" || strings.HasPrefix(err.Error(), "removed from disk") {
			// The bytes are gone; only the record purge failed.
			s.report(r.Context(), telemetry.Signal{
				Event: telemetry.EventDeleteFailed, Library: f.Library, FileID: f.ID,
				Path: f.Path, Detail: "bytes removed but the record was not", Err: err,
			})
			jsonError(w, http.StatusInternalServerError, err.Error())
			return
		}
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "trashed": dest})
}
