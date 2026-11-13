package scan

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/fsmove"
	"github.com/tidecomb/tidecomb-server/internal/smartcut"
	"github.com/tidecomb/tidecomb-server/internal/trash"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// CutOutcome is one file's result from CutFile.
type CutOutcome struct {
	ID   string
	Path string
	// NewID is set only for a "save as new" cut: the id of the second
	// record minted for the trimmed file. Empty for an in-place cut,
	// which keeps ID's own record.
	NewID string
	// NewPath is NewID's library-relative path, set alongside it.
	NewPath string
	// Notes names the audio/subtitle tracks a smart cut dropped
	// (smartcut.Plan.Notes); empty when it kept them all, and always for a
	// plain cut, which keeps every stream.
	Notes string
	// Plan is the smart cut's realized plan (nil for a plain cut), set
	// even when the cut failed once one was computed: job history records
	// what was copied and what re-encoded, and whether it fell back.
	Plan *smartcut.Plan
}

// CutFile performs a lossless (-c copy) trim of the video file identified
// by id, following one of the video cutter item's two save verbs:
//
//   - saveAsNew == false ("Save cut"): the trimmed result replaces the
//     file at its existing path, and the original is retired to the
//     library's trash. The record keeps its id and its path, so this
//     finishes with a plain RefreshFile — no FileIDByPath/MoveFile step,
//     unlike ConvertMovFile's identically-shaped reindex. That function
//     needs MoveFile because a .mov->.mp4 conversion changes the file's
//     extension and therefore its path; a cut never does, since the
//     trimmed output is written under a hidden name and then renamed onto
//     the *exact* original path once retiring the original has vacated
//     it, so the record's path is never actually different.
//   - saveAsNew == true ("Save as new"): the trimmed result is written to
//     a new file beside the original, which is left completely
//     untouched and keeps its own record unchanged. This is the upload
//     path's counterpart: ExtractInto + PutFile mint a second record for
//     the new bytes, exactly as handleUploadComplete does for an upload.
//
// Both preserve the source's star rating (restoreRating) across the
// remux, which -c copy silently drops.
//
// The expensive, failure-prone step — the ffmpeg remux itself — runs
// first, against the caller's ctx, while the original is completely
// untouched; a client disconnecting during it is safe to abort (nothing
// has been committed yet). Everything after a successful remux — retiring
// the original, placing the result, and reindexing — runs under
// context.WithoutCancel, the same reasoning edit.go's handleChapterUpdate
// documents: the bytes are already on disk, so a dropped connection must
// not abort the commit and leave the library half-migrated (see
// TC-0120).
func CutFile(ctx context.Context, s *db.Store, lib config.Library, id string, rng videocut.Range, saveAsNew bool, restoreRating *int) (CutOutcome, error) {
	overallStart := time.Now()
	rel, _, _, err := s.FileIdentity(ctx, id)
	if err != nil {
		return CutOutcome{}, fmt.Errorf("loading file %s: %w", id, err)
	}
	out := CutOutcome{ID: id, Path: rel}
	src := filepath.Join(lib.Path, filepath.FromSlash(rel))

	// ".tccut-" is registered in remux.TempPrefixes (internal/remux/sweep.go)
	// so an abandoned one — the process dying between a successful Write and
	// the commit steps below — is still collected by the maintenance sweep.
	tmp := filepath.Join(filepath.Dir(src), ".tccut-"+db.NewID()+filepath.Ext(src))
	remuxStart := time.Now()
	if err := videocut.Write(ctx, src, tmp, rng, restoreRating); err != nil {
		return out, err
	}
	remuxElapsed := time.Since(remuxStart)

	return commitCutResult(ctx, s, lib, id, rel, src, tmp, saveAsNew, overallStart, remuxElapsed, "video cut")
}

// CutFileSmart performs a frame-exact trim of the video file identified by
// id via internal/smartcut.Write: unlike CutFile, rng need not land on a
// keyframe at either end — see that package's own doc comment for how it
// gets there (re-encoding only the slivers a keyframe-only cut cannot
// reach, joined to a lossless stream-copied middle). profile supplies the
// quality/audio bitrate for any segment that must be re-encoded; its own
// Codec field is not necessarily honored — smartcut.Write always matches
// the source's own codec instead, which is smartcut's own package doc's
// concern, not this function's.
//
// Everything after a successful smartcut.Write — retiring the original (or
// minting a second record), and reindexing — is identical to CutFile's own
// commit, sharing commitCutResult with it rather than a second copy of that
// logic: the id-preserving placement dance does not care which package
// produced the trimmed bytes at tmp.
//
// opts is passed straight through to smartcut.Write — see
// smartcut.WriteOptions' own doc comment for what it reports and when
// (job-queue item stage 7). The zero value wires nothing, so every caller
// with no job to report into (every test, and CutFile's own plain-cut
// sibling has no equivalent at all) costs nothing extra.
func CutFileSmart(ctx context.Context, s *db.Store, lib config.Library, id string, rng videocut.Range, saveAsNew bool, profile encodeprofile.Profile, restoreRating *int, opts smartcut.WriteOptions) (CutOutcome, smartcut.Plan, error) {
	overallStart := time.Now()
	rel, _, _, err := s.FileIdentity(ctx, id)
	if err != nil {
		return CutOutcome{}, smartcut.Plan{}, fmt.Errorf("loading file %s: %w", id, err)
	}
	out := CutOutcome{ID: id, Path: rel}
	src := filepath.Join(lib.Path, filepath.FromSlash(rel))

	// ".tcsmartcut-" is registered in remux.TempPrefixes for the same dual
	// use ".tccut-"/".tcencode-" already document: internal/smartcut.Write's
	// own scratch segments and Run output temp, and again here as the
	// hidden scratch name this function renames the finished result onto
	// the original's exact path from.
	tmp := filepath.Join(filepath.Dir(src), ".tcsmartcut-"+db.NewID()+filepath.Ext(src))
	remuxStart := time.Now()
	plan, err := smartcut.Write(ctx, src, tmp, rng, profile, restoreRating, opts)
	out.Plan = &plan
	if err != nil {
		return out, plan, err
	}
	remuxElapsed := time.Since(remuxStart)

	cutOut, err := commitCutResult(ctx, s, lib, id, rel, src, tmp, saveAsNew, overallStart, remuxElapsed, "video smart cut")
	cutOut.Notes, cutOut.Plan = plan.Notes, &plan
	return cutOut, plan, err
}

// commitCutResult is CutFile's and CutFileSmart's shared second half: place
// tmp (a finished, already-correct trimmed file) per one of the item's two
// save verbs, and reindex — the id-preserving placement dance neither
// caller's own remux step has any part in. See CutFile's own doc comment
// for why "Save cut" needs no FileIDByPath/MoveFile step the way
// ConvertMovFile's identically-shaped reindex does, and why "Save as new"
// mints a second record via ExtractInto + PutFile, the upload path's
// counterpart.
//
// Everything here runs under context.WithoutCancel — the bytes at tmp
// already exist in full by the time this is called, so a dropped
// connection must not abort the commit and leave the library
// half-migrated (TC-0120).
// label names the operation in the log line ("video cut", "video smart
// cut") so the two are distinguishable without a third field.
func commitCutResult(ctx context.Context, s *db.Store, lib config.Library, id, rel, src, tmp string, saveAsNew bool, overallStart time.Time, remuxElapsed time.Duration, label string) (CutOutcome, error) {
	out := CutOutcome{ID: id, Path: rel}
	ctx = context.WithoutCancel(ctx)

	// reindexElapsed covers everything after a successful remux: retiring
	// the original (or placing the new file) and re-reading it back into
	// the index. Logged alongside remuxElapsed — see the remux line
	// videocut.Write/smartcut.Write already emit for their own finer
	// breakdown — so a slow cut is diagnosable from the log without having
	// to reproduce it (video cutter item, real-use report 2026-09-11; see
	// [[real-library-layout-for-verification]]).
	reindexStart := time.Now()

	if saveAsNew {
		placed, err := fsmove.MoveReserved(tmp, lib.Path, siblingRel(rel, " (cut)", filepath.Ext(rel)))
		if err != nil {
			return out, fmt.Errorf("cut succeeded but could not place the new file (left at %s): %w", tmp, err)
		}
		finalRel := relPath(lib.Path, placed)
		doc, err := ExtractInto(ctx, lib, finalRel, ExtractOptions{Normalize: false})
		if err != nil {
			return out, fmt.Errorf("cut succeeded but metadata extraction failed for %s: %w", finalRel, err)
		}
		st, err := os.Stat(placed)
		if err != nil {
			return out, err
		}
		doc.ID = db.NewID()
		doc.Path = finalRel
		doc.Mtime = st.ModTime().Unix()
		doc.Size = st.Size()
		csig, _ := ContentSignature(placed)
		doc.Csig = csig
		mtime, size := doc.Mtime, doc.Size
		doc.MetaMtime, doc.MetaSize = &mtime, &size
		doc.LastSeen = time.Now().UnixNano()
		if err := s.PutFile(ctx, doc); err != nil {
			return out, fmt.Errorf("cut succeeded but could not index %s: %w", finalRel, err)
		}
		out.NewID, out.NewPath = doc.ID, finalRel
		slog.Info(label, "path", rel, "verb", "save_as_new",
			"remux_elapsed", remuxElapsed, "reindex_elapsed", time.Since(reindexStart),
			"total_elapsed", time.Since(overallStart))
		return out, nil
	}

	// "Save cut": the original is retired only now, after the trimmed
	// output already exists in full — the point of writing to tmp first
	// rather than remuxing directly over src is that the original stays
	// untouched through the one step most likely to fail (an ffmpeg run
	// over a whole file), and only these two fast, low-risk renames follow
	// a remux that has already fully succeeded.
	if _, err := trash.Retire(lib.Path, src); err != nil {
		return out, fmt.Errorf("cut succeeded but could not retire the original: %w", err)
	}
	if err := os.Rename(tmp, src); err != nil {
		return out, fmt.Errorf(
			"original retired to trash but could not place the cut result (left at %s): %w", tmp, err)
	}
	_, _, err := RefreshFile(ctx, s, lib, id)
	if err != nil {
		slog.Error(label, "path", rel, "verb", "save_cut",
			"remux_elapsed", remuxElapsed, "reindex_elapsed", time.Since(reindexStart),
			"total_elapsed", time.Since(overallStart), "err", err)
	} else {
		slog.Info(label, "path", rel, "verb", "save_cut",
			"remux_elapsed", remuxElapsed, "reindex_elapsed", time.Since(reindexStart),
			"total_elapsed", time.Since(overallStart))
	}
	return out, err
}

// siblingRel is the library-relative destination for a "save as new" write
// that keeps a file's picture but not its identity: the same directory as
// rel, with suffix inserted before the extension. ext is a parameter
// rather than derived from rel because a "save as new" write can also
// change container (ApplyProfileFile's own .mov->.mp4 auto-conversion) —
// the destination's real extension is not always rel's own. Generalized
// from the video cutter's original cutSiblingRel (" (cut)", always rel's
// own extension) so the encode UI overhaul's save-as-new encode
// (" (encoded)") can share it rather than duplicate it — see that item's
// own finding for why the destination-naming half is the easy part and the
// collision-safe commit path (below, and in applyprofile.go) is the real
// work. fsmove.MoveReserved (via fsmove.Reserve) appends a numeric suffix
// if the resulting name is already taken, exactly as an ordinary upload's
// placement collision is handled — this never fails a save because two
// files happen to share a name.
func siblingRel(rel, suffix, ext string) string {
	dir := filepath.Dir(rel)
	base := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
	name := base + suffix + ext
	if dir == "." {
		return name
	}
	return filepath.ToSlash(filepath.Join(dir, name))
}
