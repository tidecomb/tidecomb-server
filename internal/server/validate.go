package server

// handleValidate backs the dashboard's "Validate (check for damage)…" action:
// the library page's "Check files for damage…" (the verify scan tier) scoped
// to a selection — one file from its detail page, or a multi-select batch —
// instead of a whole library. See scan.ValidateFiles for the per-file
// decision.
//
// It differs from "Refresh metadata from file" (refresh.go) the way the
// verify tier differs from `all`: Refresh re-reads every selected file
// unconditionally, Validate re-reads only the files whose content moved on
// and checks the rest for truncation. The preview is the same — which files
// can be touched at all — so POST /api/files/validate/summary is served by
// handleRefreshSummary.

import (
	"fmt"
	"net/http"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// validateIncomplete names one file whose container declares more bytes than
// it holds. ID is there for click-through to the file.
type validateIncomplete struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Missing int64  `json:"missing"`
	// MissingSeconds is the playing time lost, when the sample tables say.
	MissingSeconds float64 `json:"missing_seconds,omitempty"`
}

// validateTrailing names one file with stray data after complete media.
type validateTrailing struct {
	ID    string `json:"id"`
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// validateEditList names one file whose edit list plays the same media more
// than once — fixable with Repair file (internal/server/repair.go).
type validateEditList struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

type validateResult struct {
	Requested       int                  `json:"requested"`
	Unchanged       int                  `json:"unchanged"` // content matches the index
	Changed         int                  `json:"changed"`   // content moved on; metadata re-read from the file
	Incomplete      []validateIncomplete `json:"incomplete"`
	EditListReplays []validateEditList   `json:"edit_list_replays"`
	TrailingData    []validateTrailing   `json:"trailing_data"`
	Skipped         []batchItem          `json:"skipped"`
	Failed          []batchItem          `json:"failed"`
}

// handleValidate validates every "planned" file. Per-file problems are
// reported without aborting the rest, the batch convention.
func (s *Server) handleValidate(w http.ResponseWriter, r *http.Request) {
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
	items := s.buildRefreshPlan(ctx, caller(r), files)

	res := validateResult{
		Requested:       len(items),
		Incomplete:      []validateIncomplete{},
		EditListReplays: []validateEditList{},
		TrailingData:    []validateTrailing{},
		Skipped:         []batchItem{},
		Failed:          []batchItem{},
	}
	byID := make(map[string]db.File, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}
	byLib := map[string][]db.File{}
	var order []string
	for _, it := range items {
		if it.Status != refreshPlanned {
			reason := it.Status
			if it.Reason != "" {
				reason = it.Reason
			}
			res.Skipped = append(res.Skipped, batchItem{Path: it.Path, Reason: reason})
			continue
		}
		f := byID[it.ID]
		if _, seen := byLib[f.Library]; !seen {
			order = append(order, f.Library)
		}
		byLib[f.Library] = append(byLib[f.Library], f)
	}

	for _, libID := range order {
		libFiles := byLib[libID]
		lib, err := s.library(ctx, libID)
		if err != nil {
			for _, f := range libFiles {
				res.Failed = append(res.Failed, batchItem{Path: f.Path, Reason: "unknown library"})
			}
			continue
		}
		verdicts, err := scan.ValidateFiles(ctx, s.store, *lib, libFiles)
		if err != nil {
			s.internalError(w, err)
			return
		}
		// One recorder per library, as in handleRefresh: it is what raises or
		// retracts media_incomplete exactly as a library verify sweep would.
		rec := s.newRecorder(ctx, *lib)
		for _, v := range verdicts {
			if v.Checked {
				rec.integrity(scan.Incomplete{ID: v.ID, Path: v.Path, Missing: v.Missing,
					MissingSeconds: v.MissingSeconds, DeepChecked: true,
					EditListReplays: v.EditListReplays, TrailingJunk: v.TrailingJunk})
				if v.TrailingJunk > 0 {
					res.TrailingData = append(res.TrailingData, validateTrailing{ID: v.ID, Path: v.Path, Bytes: v.TrailingJunk})
				}
				if v.EditListReplays {
					res.EditListReplays = append(res.EditListReplays, validateEditList{ID: v.ID, Path: v.Path})
				}
				if v.Missing > 0 {
					res.Incomplete = append(res.Incomplete,
						validateIncomplete{ID: v.ID, Path: v.Path, Missing: v.Missing, MissingSeconds: v.MissingSeconds})
				}
			}
			switch v.Status {
			case scan.ValidateUnchanged:
				res.Unchanged++
			case scan.ValidateChanged:
				res.Changed++
			default:
				reason := "failed"
				if v.Err != nil {
					reason = v.Err.Error()
				}
				res.Failed = append(res.Failed, batchItem{Path: v.Path, Reason: reason})
			}
		}
		rec.close()
	}

	writeJSON(w, res)
}
