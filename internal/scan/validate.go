package scan

// ValidateFiles is the verify tier ("Check files for damage…") scoped to a
// selection of files rather than a whole library: the dashboard's Validate
// action on one file or a multi-select batch.
//
// Per file it makes the same decision verifiedPendingFiles makes during a
// library sweep, with one difference that matters for a selection: the stat
// witness is compared against a *live* os.Stat rather than the stat the last
// walk stored. A file replaced since the last scan has never been walked, so
// its stored stat still describes the old bytes; only the live one notices.
//
//   - Witness drifted, or the content signature no longer matches the stored
//     csig (an edit that preserved both mtime and size) → the file changed,
//     and is re-extracted — which is also where its completeness is checked
//     (extractAV), exactly as in a sweep.
//   - Otherwise the file is unchanged and extraction would never look at it,
//     so the completeness check runs here directly, as the sweep does for
//     files whose signature still matches.
//
// Re-extracting a changed file replaces the record's descriptive fields with
// the file's own — which, for a file replaced by one an outside tool stripped
// of its tags, discards the tags the index still held. That is the verify
// tier's defined behavior and is left alone here; restoring them is the
// separate "Set file metadata from database" action, which has to run first.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
)

// Validate verdict statuses.
const (
	ValidateUnchanged = "unchanged" // content matches the index; integrity checked if checkable
	ValidateChanged   = "changed"   // content moved on; metadata re-read from the file
	ValidateFailed    = "failed"    // unreadable, or re-extraction failed
)

// Verdict is ValidateFiles' result for one file. Checked/Missing carry the
// completeness verdict exactly as Incomplete does (Checked false = no cheap
// check exists for this container, or it did not run).
type Verdict struct {
	ID      string
	Path    string // library-relative
	Status  string
	Checked bool
	Missing int64
	// EditListReplays is the edit-list half of the integrity verdict (see
	// Incomplete); meaningful only when Checked.
	EditListReplays bool
	// MissingSeconds and TrailingJunk complete the verdict (see Incomplete);
	// meaningful only when Checked.
	MissingSeconds float64
	TrailingJunk   int64
	Err            error
}

// ValidateFiles validates files, all of which must belong to lib. Photos that
// changed are re-read in one batched exiftool pass (RefreshPhotos); video and
// audio each cost their own RefreshFile. Verdicts are returned in input
// order. The only error returned is one that stops the whole pass (a
// database failure writing photo updates); per-file problems are verdicts.
func ValidateFiles(ctx context.Context, s *db.Store, lib config.Library, files []db.File) ([]Verdict, error) {
	out := make([]Verdict, len(files))
	var photoIdx []int
	for i, f := range files {
		v := Verdict{ID: f.ID, Path: f.Path}
		abs := filepath.Join(lib.Path, filepath.FromSlash(f.Path))
		changed, err := contentChanged(abs, f)
		if err != nil {
			v.Status, v.Err = ValidateFailed, err
			out[i] = v
			continue
		}
		if !changed {
			v.Status = ValidateUnchanged
			if integrityCheckable(f.Path) {
				in := inspect(abs)
				v.Checked, v.Missing, v.EditListReplays = true, in.Missing, replaysMedia(abs)
				v.MissingSeconds, v.TrailingJunk = in.MissingSeconds, in.TrailingJunk
			}
			out[i] = v
			continue
		}
		if kind, _ := KindForExt(f.Path); kind == config.MediaTypePhoto {
			out[i] = v
			photoIdx = append(photoIdx, i)
			continue
		}
		checked, missing, err := RefreshReplacedFile(ctx, s, lib, f.ID)
		v.Checked, v.Missing = checked, missing
		if checked {
			// RefreshFile reports truncation only; the edit list is read
			// here, after it, from the file as it now is.
			v.EditListReplays = replaysMedia(abs)
			in := inspect(abs)
			v.MissingSeconds, v.TrailingJunk = in.MissingSeconds, in.TrailingJunk
		}
		if err != nil {
			v.Status, v.Err = ValidateFailed, err
		} else {
			v.Status = ValidateChanged
		}
		out[i] = v
	}

	if len(photoIdx) > 0 {
		ids := make([]string, len(photoIdx))
		for n, i := range photoIdx {
			ids[n] = out[i].ID
		}
		failed, err := RefreshPhotos(ctx, s, lib, ids)
		if err != nil {
			return nil, err
		}
		for _, i := range photoIdx {
			if ferr, bad := failed[out[i].ID]; bad {
				out[i].Status, out[i].Err = ValidateFailed, ferr
			} else {
				out[i].Status = ValidateChanged
			}
		}
	}
	return out, nil
}

// contentChanged reports whether the file on disk no longer matches what its
// record was extracted from: the stat witness first (free), then the bounded
// content signature, which is what catches an edit preserving both mtime and
// size. A record with no stored signature has nothing to compare against, so
// it counts as changed — re-extracting it is also what stores one.
func contentChanged(abs string, f db.File) (bool, error) {
	st, err := os.Stat(abs)
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", f.Path, err)
	}
	if f.MetaMtime == nil || f.MetaSize == nil ||
		*f.MetaMtime != st.ModTime().Unix() || *f.MetaSize != st.Size() {
		return true, nil
	}
	if f.Csig == "" {
		return true, nil
	}
	sig, err := ContentSignature(abs)
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", f.Path, err)
	}
	return sig != f.Csig, nil
}
