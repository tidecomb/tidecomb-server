package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"

	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/similar"
	"github.com/tidecomb/tidecomb-server/internal/similarreport"
)

// similarIDChunk bounds one id lookup under SQLite's bound-variable limit,
// the same chunk size db.FileIDsByPaths uses.
const similarIDChunk = 400

// similarReportDir is where the last report per kind lives. With no data
// directory there is nowhere to keep one, and the store reads as empty
// rather than writing relative to the working directory.
func similarReportDir(dataDir string) string {
	if dataDir == "" {
		return ""
	}
	return filepath.Join(dataDir, "similar")
}

// similarMember is one group member as served: the file as the index holds
// it now, plus the run's score (photos only; absent otherwise, never 0).
type similarMember struct {
	search.Result
	Score *int `json:"score,omitempty"`
}

type similarGroup struct {
	Members []similarMember `json:"members"`
}

func (g similarGroup) totalSize() int64 {
	var n int64
	for _, m := range g.Members {
		n += m.Size
	}
	return n
}

// similarResp is the response for GET /api/tools/similar. With no report
// yet it is a 200 with empty groups and no created_at, not a 404, so the
// page can say "No report yet".
type similarResp struct {
	Kind      string                `json:"kind"`
	CreatedAt *time.Time            `json:"created_at,omitempty"`
	CreatedBy string                `json:"created_by,omitempty"`
	Params    *similarreport.Params `json:"params,omitempty"`
	// ScanSeconds is how long the run's similarity helper took; absent on
	// a report written before it was recorded.
	ScanSeconds float64        `json:"scan_seconds,omitempty"`
	Groups      []similarGroup `json:"groups"`
	// GroupCount and FileCount describe what this caller is shown.
	GroupCount int `json:"group_count"`
	FileCount  int `json:"file_count"`
	// Gone counts members the caller could read that no longer resolve —
	// deleted, or moved to another library (which mints a new id) — since
	// the run. It is the cue that a rescan might be worth running.
	Gone int `json:"gone"`
	// Hidden counts members in libraries the caller cannot read.
	Hidden int `json:"hidden"`
	// Running reports a scan for this kind in flight (similarjob.go). The
	// report shown stays the previous one until that scan succeeds.
	Running bool `json:"running"`
	// Available reports whether this server can run a scan at all (the
	// helper binary is installed). The tools.similar capability says only
	// that the API exists.
	Available bool `json:"available"`
}

// handleSimilar serves the last similar-media report for one kind, resolved
// against the index as it stands now and filtered to what the caller can
// read. The report file is never rewritten during cleanup: a deleted member
// stops resolving, a group left with fewer than two members disappears, and
// an in-library move or organize keeps the id, so the member stays with its
// new path. Acting on a member is the existing write-gated Selector{ids}
// actions, so this read-scoped view grants nothing.
func (s *Server) handleSimilar(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	if !similarreport.ValidKind(kind) {
		jsonError(w, http.StatusBadRequest, "kind must be one of: photo, video, audio")
		return
	}
	resp := similarResp{
		Kind: kind, Groups: []similarGroup{},
		Available: s.similarRuns.available(),
		Running:   s.similarRuns.runningKind() == kind,
	}

	rep, err := s.similarReports.Load(kind)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if rep == nil {
		writeJSON(w, resp)
		return
	}
	createdAt, params := rep.CreatedAt, rep.Params
	resp.CreatedAt, resp.CreatedBy, resp.Params = &createdAt, rep.CreatedBy, &params
	resp.ScanSeconds = rep.ScanSeconds

	// nil = global admin (no restriction). A member in a library the caller
	// cannot read is counted as hidden and never looked up — which also
	// keeps a reader with no libraries from reaching the query at all,
	// where an empty Libraries slice would mean "unrestricted".
	libs, err := s.readableLibraries(r.Context(), caller(r))
	if err != nil {
		s.internalError(w, err)
		return
	}
	var readable map[string]bool
	if libs != nil {
		readable = make(map[string]bool, len(libs))
		for _, id := range libs {
			readable[id] = true
		}
	}
	visible := func(m similarreport.Member) bool { return readable == nil || readable[m.Library] }

	var ids []string
	seen := map[string]bool{}
	for _, g := range rep.Groups {
		for _, m := range g.Members {
			if visible(m) && !seen[m.ID] {
				seen[m.ID] = true
				ids = append(ids, m.ID)
			}
		}
	}
	current := make(map[string]search.Result, len(ids))
	for start := 0; start < len(ids); start += similarIDChunk {
		chunk := ids[start:min(start+similarIDChunk, len(ids))]
		// Libraries is repeated as access control even though every id was
		// pre-filtered by its recorded library: the recorded library is the
		// report's, the index's is authoritative.
		results, _, err := search.Run(r.Context(), s.store, search.Query{IDs: chunk, Libraries: libs})
		if err != nil {
			s.internalError(w, err)
			return
		}
		for _, res := range results {
			current[res.ID] = res
		}
	}

	for _, g := range rep.Groups {
		members := make([]similarMember, 0, len(g.Members))
		for _, m := range g.Members {
			if !visible(m) {
				resp.Hidden++
				continue
			}
			res, ok := current[m.ID]
			if !ok {
				resp.Gone++
				continue
			}
			members = append(members, similarMember{Result: res, Score: m.Score})
		}
		if len(members) < 2 {
			continue
		}
		resp.Groups = append(resp.Groups, similarGroup{Members: members})
		resp.FileCount += len(members)
	}
	// Largest groups first, so cleanup starts where it frees the most. Total
	// size rather than "all but the largest": members differ, and which one
	// to keep is the user's call. Members keep their order — the first is
	// the one the scores are measured from.
	slices.SortStableFunc(resp.Groups, func(a, b similarGroup) int {
		return cmp.Compare(b.totalSize(), a.totalSize())
	})
	resp.GroupCount = len(resp.Groups)
	writeJSON(w, resp)
}

// similarCacheDir is czkawka's perceptual-hash cache: the directory the CLI
// (`tidecomb similar`) and the Docker image already use, so a CLI run and a server
// run warm the same hashes. With no data directory the tool's own default is
// left in place.
func similarCacheDir(dataDir string) string {
	if dataDir == "" {
		return ""
	}
	return filepath.Join(dataDir, "czkawka")
}

// Tolerance bounds, czkawka's own. Zero means its default.
const (
	similarMaxDifferenceMax = 40
	similarToleranceMax     = 20
)

// similarStartReq is POST /api/tools/similar's body. There is deliberately
// no libraries[]: a run always covers every library holding the kind, since
// a narrowed run would replace everyone's report with a subset.
type similarStartReq struct {
	Kind string `json:"kind"`
	// MaxDifference is the photo tolerance (0-40), Tolerance the video one
	// (0-20). Each is refused for any other kind rather than ignored.
	MaxDifference *int `json:"max_difference"`
	Tolerance     *int `json:"tolerance"`
}

// handleSimilarStart starts a similar-media run (adminOnly): 202 with the
// job, 409 while any run is in flight or when no library holding the kind
// is online, 503 when this server cannot run one at all. The work runs
// under s.ctx, and its outcome is on the Jobs screen and in job history.
func (s *Server) handleSimilarStart(w http.ResponseWriter, r *http.Request) {
	var req similarStartReq
	dec := json.NewDecoder(r.Body)
	// Unknown fields are refused, libraries[] above all: a client that sent
	// one must not believe it narrowed the run.
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if !similarreport.ValidKind(req.Kind) {
		jsonError(w, http.StatusBadRequest, "kind must be one of: photo, video, audio")
		return
	}
	var params similarreport.Params
	if req.MaxDifference != nil {
		if req.Kind != similar.KindPhoto {
			jsonError(w, http.StatusBadRequest, "max_difference applies to photo runs only")
			return
		}
		if *req.MaxDifference < 0 || *req.MaxDifference > similarMaxDifferenceMax {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("max_difference must be 0-%d", similarMaxDifferenceMax))
			return
		}
		params.MaxDifference = *req.MaxDifference
	}
	if req.Tolerance != nil {
		if req.Kind != similar.KindVideo {
			jsonError(w, http.StatusBadRequest, "tolerance applies to video runs only")
			return
		}
		if *req.Tolerance < 0 || *req.Tolerance > similarToleranceMax {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("tolerance must be 0-%d", similarToleranceMax))
			return
		}
		params.Tolerance = *req.Tolerance
	}
	if !s.similarRuns.available() {
		jsonError(w, http.StatusServiceUnavailable,
			"similar matching isn't available on this server: a helper tool is missing (Settings › Server)")
		return
	}
	if s.dataDir == "" {
		jsonError(w, http.StatusServiceUnavailable, "this server has no data directory to keep a report in")
		return
	}
	if running := s.similarRuns.runningKind(); running != "" {
		jsonError(w, http.StatusConflict, "a similar scan for "+similarKindNoun(running)+" is already running")
		return
	}

	libs, err := similarreport.Libraries(r.Context(), s.store, req.Kind)
	if errors.Is(err, similarreport.ErrNoLibraries) {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		s.internalError(w, err)
		return
	}
	online, offline := similarreport.Online(libs)
	if len(online) == 0 {
		jsonError(w, http.StatusConflict, "no library holding "+similarKindNoun(req.Kind)+" is online")
		return
	}

	by := actorOf(caller(r))
	ctx, job, ok := s.similarRuns.begin(s.ctx, req.Kind, by)
	if !ok {
		// Lost a race with another start since the check above.
		jsonError(w, http.StatusConflict, "a similar scan is already running")
		return
	}
	go s.runSimilar(ctx, req.Kind, params, online, offline, by)

	slog.Info("similar scan started", "kind", req.Kind, "libraries", len(online), "user", by.Username)
	// The view begin returned, not a fresh snapshot: a fast run may already
	// have finished and left the live list.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(job)
}

// runSimilar is one run's worker: czkawka, then the path → id resolve,
// then the save. It saves only on success, so a failed or cancelled run
// leaves the previous report in place; and it checks for a cancel after
// every step, so one that lands after czkawka has finished still saves
// nothing.
func (s *Server) runSimilar(ctx context.Context, kind string, params similarreport.Params, libs, offline []config.Library, by jobActor) {
	summary, err := s.similarScan(ctx, kind, params, libs, by)
	if summary != nil {
		for _, lib := range offline {
			summary.SkippedOffline = append(summary.SkippedOffline, lib.ID)
		}
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		err = fmt.Errorf("Similar scan failed: %w", err)
		slog.Warn("similar scan failed", "kind", kind, "err", err)
	}
	s.similarRuns.finish(summary, err)
}

func (s *Server) similarScan(ctx context.Context, kind string, params similarreport.Params, libs []config.Library, by jobActor) (*similarSummary, error) {
	dirs := make([]string, len(libs))
	for i, lib := range libs {
		dirs[i] = lib.Path
	}
	began := time.Now()
	groups, err := s.similarRuns.run(ctx, similar.Options{
		Kind: kind, Dirs: dirs,
		MaxDifference: params.MaxDifference, Tolerance: params.Tolerance,
	}, similarCacheDir(s.dataDir))
	if err != nil {
		return nil, err
	}
	scanSeconds := time.Since(began).Seconds()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rep, err := similarreport.Resolve(ctx, s.store, libs, kind, groups)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rep.CreatedAt = time.Now().UTC()
	rep.CreatedBy = by.Username
	rep.Params = params
	rep.ScanSeconds = scanSeconds
	if err := s.similarReports.Save(rep); err != nil {
		return nil, err
	}
	createdAt := rep.CreatedAt
	return &similarSummary{
		Kind: kind, Groups: len(rep.Groups), Files: rep.FileCount(),
		DroppedUnindexed: rep.Unindexed, DroppedGroups: rep.DroppedGroups,
		ReportAt: &createdAt, ScanSeconds: scanSeconds,
	}, nil
}
