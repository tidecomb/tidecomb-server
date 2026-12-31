package server

// Repair file (docs/user/repair.md): fixes known structural problems in a
// media file without re-encoding it, from the file detail page.
//
// GET /api/files/{id}/repair lists what applies to the file right now,
// computed live from the file (not from diagnostics, which may be stale);
// POST applies all of it, in this order:
//
//   - trailing_data: stray bytes after complete media (mp4tags.Integrity) —
//     copy everything before them; nothing is lost.
//   - truncated: the file was cut short — scan.TrimTruncated ends it cleanly
//     at the media that is present (a lossless stream copy). The missing
//     part is gone; the summary says how much.
//   - edit_list_replay: an edit list that plays the same media more than
//     once (internal/editlist) — the duplicate entry is removed.
//
// Junk goes first because the other two read the file's structure, and a
// truncation trim rewrites the file (and its edit lists) anyway.
//
// The write never touches the original's bytes: the fix is made to a synced
// copy beside it, checked, and renamed over the original — the same
// discipline as tagwrite's copy route. A repair can change the file's length,
// so it is never made in place (go doc ./internal/mp4tags). The record is then re-derived from the file (scan.RefreshFile),
// and the recorder retracts the file's edit_list_replays finding.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"

	"github.com/tidecomb/tidecomb-server/internal/editlist"
	"github.com/tidecomb/tidecomb-server/internal/fsattr"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// Repair kinds on the wire.
const (
	repairTrailingKind  = "trailing_data"
	repairTruncatedKind = "truncated"
	repairEditListKind  = "edit_list_replay"
)

// repairTempPrefix names the repair's work copy. Registered in
// remux.TempPrefixes so temp_sweep collects one a crash left behind — it is
// as large as the file it copies.
const repairTempPrefix = ".tcrepair-"

type repairIssue struct {
	Kind    string `json:"kind"`
	Summary string `json:"summary"`
}

type repairIssuesResp struct {
	Issues []repairIssue `json:"issues"`
}

type repairDone struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

type repairResp struct {
	File     *search.Result `json:"file"`
	Repaired []repairDone   `json:"repaired"`
	Notes    []string       `json:"notes"`
}

// repairIssues reports what Repair would fix in abs.
func repairIssues(abs string) []repairIssue {
	issues := []repairIssue{}
	if !mp4tags.IsContainer(abs) {
		return issues
	}
	in, _ := mp4tags.Inspect(abs)
	if in.TrailingJunk > 0 {
		issues = append(issues, repairIssue{
			Kind: repairTrailingKind,
			Summary: fmt.Sprintf("%s of stray data follow the end of the media, left there by "+
				"another program. Nothing is missing; Repair removes the stray data.", humanBytes(in.TrailingJunk)),
		})
	}
	if in.Missing > 0 {
		lost := humanBytes(in.Missing) + " of media is"
		if in.MissingSeconds >= 0.05 {
			lost = "the last " + humanSeconds(in.MissingSeconds) + " are"
		}
		issues = append(issues, repairIssue{
			Kind: repairTruncatedKind,
			Summary: "The file was cut short: " + lost + " missing and cannot be recovered " +
				"without a backup. Repair ends the file cleanly at what is there, so it plays, " +
				"seeks and edits normally; nothing that is present is lost or re-encoded.",
		})
	}
	if ok, _ := editlist.Replays(abs); ok {
		issues = append(issues, repairIssue{
			Kind: repairEditListKind,
			Summary: "The edit list plays the same media more than once, so this file " +
				"reads longer than it is and any encode or remux repeats it. " +
				"Repair removes the duplicate entry; nothing is re-encoded.",
		})
	}
	return issues
}

// repairTarget resolves and gates a repair request, writing the error
// response itself. Gate order follows handleChapterUpdate.
func (s *Server) repairTarget(w http.ResponseWriter, r *http.Request) (*search.Result, string, bool) {
	f := s.fileByID(w, r)
	if f == nil {
		return nil, "", false
	}
	if !caller(r).canWrite(f.Library) {
		jsonError(w, http.StatusForbidden, "write access required")
		return nil, "", false
	}
	abs, err := s.absPath(r.Context(), f)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return nil, "", false
	}
	return f, abs, true
}

func (s *Server) handleRepairIssues(w http.ResponseWriter, r *http.Request) {
	_, abs, ok := s.repairTarget(w, r)
	if !ok {
		return
	}
	writeJSON(w, repairIssuesResp{Issues: repairIssues(abs)})
}

func (s *Server) handleRepair(w http.ResponseWriter, r *http.Request) {
	f, abs, ok := s.repairTarget(w, r)
	if !ok {
		return
	}
	lib, err := s.library(r.Context(), f.Library)
	if err != nil {
		s.internalError(w, err)
		return
	}
	resp := repairResp{File: f, Repaired: []repairDone{}, Notes: []string{}}
	if len(repairIssues(abs)) == 0 {
		resp.Notes = append(resp.Notes, "nothing to repair: no known problem was found in this file")
		writeJSON(w, resp)
		return
	}
	if !pathWritable(lib.Path) {
		jsonError(w, http.StatusConflict,
			"library is not writable by the server: mount it read-write and run the container as a user that owns the media files")
		return
	}

	for _, issue := range repairIssues(abs) {
		// Each step re-reads the file: an earlier one may have fixed (or, for
		// a trim, rewritten) what a later one would look at.
		done, err := s.applyRepair(r.Context(), lib.Path, abs, issue.Kind)
		if err != nil {
			s.report(r.Context(), telemetry.Signal{
				Event: telemetry.EventRepairFailed, Library: f.Library, FileID: f.ID,
				Path: f.Path, Detail: "repair: " + issue.Kind, Err: err,
			})
			status := http.StatusInternalServerError
			if errors.Is(err, editlist.ErrNotRepairable) || errors.Is(err, scan.ErrTrimUnverified) {
				status = http.StatusUnprocessableEntity
			}
			msg := err.Error()
			if len(resp.Repaired) > 0 {
				msg += " (earlier repairs to this file were applied)"
			}
			jsonError(w, status, msg)
			return
		}
		if done != nil {
			resp.Repaired = append(resp.Repaired, *done)
		}
	}

	// Re-derive the record from the repaired file, as every edit does (see
	// handleFileUpdate for why the context outlives the request), and let
	// the integrity recorder retract the finding.
	refreshCtx := context.WithoutCancel(r.Context())
	checked, missing, err := scan.RefreshReplacedFile(refreshCtx, s.store, *lib, f.ID)
	if err != nil {
		slog.ErrorContext(refreshCtx, "reindexing after a repair", "library", f.Library, "path", f.Path, "err", err)
		jsonError(w, http.StatusInternalServerError, "file repaired but reindex failed: "+err.Error())
		return
	}
	if checked {
		replays, _ := editlist.Replays(abs)
		in, _ := mp4tags.Inspect(abs)
		rec := s.newRecorder(refreshCtx, *lib)
		rec.integrity(scan.Incomplete{ID: f.ID, Path: f.Path, Missing: missing,
			MissingSeconds: in.MissingSeconds, DeepChecked: true,
			EditListReplays: replays, TrailingJunk: in.TrailingJunk})
		rec.close()
	}
	if results, _, err := search.Run(refreshCtx, s.store, search.Query{ID: f.ID}); err == nil && len(results) > 0 {
		resp.File = &results[0]
	}
	writeJSON(w, resp)
}

// repairedDetail describes an edit-list repair for the result dialog.
func repairedDetail(removed int) string {
	if removed == 1 {
		return "removed 1 duplicate edit list entry; the file now plays once"
	}
	return fmt.Sprintf("removed %d duplicate edit list entries; the file now plays once", removed)
}

// applyRepair runs one repair kind against abs, re-checking first that it
// still applies (nil, nil when an earlier step already took care of it).
func (s *Server) applyRepair(ctx context.Context, libRoot, abs, kind string) (*repairDone, error) {
	switch kind {
	case repairTrailingKind:
		in, err := mp4tags.Inspect(abs)
		if err != nil || in.TrailingJunk == 0 {
			return nil, err
		}
		if err := stripTrailing(abs, in.TrailingJunk); err != nil {
			return nil, err
		}
		return &repairDone{Kind: kind, Detail: fmt.Sprintf("removed %s of stray data after the media",
			humanBytes(in.TrailingJunk))}, nil
	case repairTruncatedKind:
		in, err := mp4tags.Inspect(abs)
		if err != nil || in.Missing == 0 {
			return nil, err
		}
		// Detached from the request like the reindex below: once ffmpeg is
		// writing the copy, a dropped connection should not waste it.
		res, err := scan.TrimTruncated(context.WithoutCancel(ctx), libRoot, abs)
		if err != nil {
			return nil, err
		}
		return &repairDone{Kind: kind, Detail: fmt.Sprintf(
			"ended the file cleanly at %s (it claimed %s); the missing end cannot be recovered. "+
				"The original is kept in the library's trash (%s)",
			humanSeconds(res.After), humanSeconds(res.Before), res.Trashed)}, nil
	case repairEditListKind:
		if ok, err := editlist.Replays(abs); err != nil || !ok {
			return nil, err
		}
		removed, err := repairEditList(abs)
		if err != nil {
			return nil, err
		}
		return &repairDone{Kind: kind, Detail: repairedDetail(removed)}, nil
	}
	return nil, fmt.Errorf("unknown repair %q", kind)
}

// stripTrailing drops the last junk bytes of abs: a synced copy of
// everything before them, checked whole, renamed over the original.
func stripTrailing(abs string, junk int64) error {
	return replaceViaCopy(abs, func(tmp *os.File, size int64) error {
		return copyPrefix(tmp, abs, size-junk)
	}, func(tmp string) error {
		in, err := mp4tags.Inspect(tmp)
		if err != nil || !in.Whole() {
			return fmt.Errorf("the copy without the stray data did not verify (%v)", err)
		}
		return nil
	})
}

// repairEditList fixes abs's edit list on a copy (replaceViaCopy) and
// reports how many duplicate entries it removed.
func repairEditList(abs string) (int, error) {
	removed := 0
	err := replaceViaCopy(abs, func(tmp *os.File, size int64) error {
		return copyPrefix(tmp, abs, size)
	}, func(tmp string) error {
		n, err := editlist.Repair(tmp)
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("found nothing to remove from the edit list")
		}
		removed = n
		// Repair never resizes the file, and the box chain must still fit
		// it exactly.
		if m, err := mp4tags.MissingBytes(tmp); err != nil || m != 0 {
			return fmt.Errorf("repaired copy failed its integrity check (missing %d bytes, %v)", m, err)
		}
		return nil
	})
	return removed, err
}

// replaceViaCopy is every in-Go repair's write path, and a video rotation's
// when always_copy_tag_writes is on: fill writes the new
// content into a synced ".tcrepair-" temp beside abs, check may modify and
// must approve it, and only then is it renamed over the original, with
// mode and ownership restored. The original is untouched on any failure.
func replaceViaCopy(abs string, fill func(tmp *os.File, size int64) error, check func(tmp string) error) error {
	restoreAttrs, _ := fsattr.PreserveTo(abs, abs)
	st, err := os.Stat(abs)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(abs), repairTempPrefix+"*"+filepath.Ext(abs))
	if err != nil {
		return fmt.Errorf("creating the work copy: %w", err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			os.Remove(tmpName)
		}
	}()
	err = fill(tmp, st.Size())
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("copying the file: %w", err)
	}
	if err := check(tmpName); err != nil {
		return err
	}
	if err := os.Rename(tmpName, abs); err != nil {
		return fmt.Errorf("replacing the original: %w", err)
	}
	committed = true
	restoreAttrs()
	return nil
}

// copyPrefix copies the first n bytes of src into dst.
func copyPrefix(dst *os.File, src string, n int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	_, err = io.CopyN(dst, in, n)
	return err
}
