package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// The Album art page's data (TC-0228 Revision §5): every lookup group's row,
// aggregated across runs and users, each expiring on its own.
//
//	GET    /api/artwork/results?state=&library=&run=&limit=&offset=
//	GET    /api/artwork/results/count     rows in review the caller can write
//	POST   /api/artwork/results/apply     {choices: [{row, candidate}], fill, replace}: a small run
//	POST   /api/artwork/results/skip      {ids}
//	POST   /api/artwork/results/search    custom search for a row (artworksearch.go)
//	DELETE /api/artwork/results?ids=|state=   Clear
//
// Rows belong to files, not to a user or a run: anyone who can write a
// row's library sees and decides it, and every route only ever reads or
// changes rows in libraries the caller can write. Reading, skipping and
// clearing send nothing anywhere, so they answer while lookups are off;
// applying downloads a picture, so it passes the switch like every lookup.
//
// A row's candidates are referred to by their index in the row (decided in
// stage 5): the row is server state, so apply needs no signed reference to
// trust what it writes, and the index survives a restart, which the
// one-file route's refs (random key per process) do not. The one-file
// candidates route still hands out refs, signed from a row's candidates
// when it answers from one.

// artworkWritableLibraries is the access scope for results: nil for a
// global admin (every library), else the libraries the caller can write.
func (s *Server) artworkWritableLibraries(ctx context.Context, id identity) ([]string, error) {
	if id.admin {
		return nil, nil
	}
	all, err := s.libraryIDs(ctx)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, l := range all {
		if id.canWrite(l) {
			out = append(out, l)
		}
	}
	return out, nil
}

// artworkResultCandidate is a row's candidate with the tier it reaches.
type artworkResultCandidate struct {
	artlookup.Candidate
	Tier artlookup.Tier `json:"tier"`
}

// artworkResultFile is what a row's file has now, for the page's left side.
type artworkResultFile struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Artist   string `json:"artist"`
	Album    string `json:"album"`
	Genre    string `json:"genre"`
	Date     string `json:"date"`
	Track    int    `json:"track,omitempty"`
	HasCover bool   `json:"has_cover"`
	// The catalog ids the file carries, so a client can say whether an apply
	// would write one.
	MusicBrainzReleaseGroupID string `json:"musicbrainz_releasegroup_id,omitempty"`
	ITunesCollectionID        string `json:"itunes_collection_id,omitempty"`
}

type artworkResultView struct {
	ID      int64  `json:"id"`
	Library string `json:"library"`
	State   string `json:"state"`
	// Tier is the auto-apply tier the lookup ran at ("" for a one-file
	// Search again).
	Tier string `json:"tier"`
	// What was looked up: an album group by artist + album, a single by
	// artist + title.
	Artist     string                   `json:"artist"`
	Album      string                   `json:"album,omitempty"`
	Title      string                   `json:"title,omitempty"`
	Single     bool                     `json:"single"`
	Candidates []artworkResultCandidate `json:"candidates"`
	// Applied is the index of the candidate written, -1 when none.
	Applied    int                 `json:"applied"`
	Run        string              `json:"run,omitempty"`
	LookedUpAt int64               `json:"looked_up_at"`
	ExpiresAt  int64               `json:"expires_at"`
	Files      []artworkResultFile `json:"files"`
	// Fill is what the lookup was asked to fill, which narrows an Apply
	// chosen; null when not recorded.
	Fill []string `json:"fill"`
	// Error says why the catalogs could not answer, on a row in nothing.
	Error string `json:"error,omitempty"`
}

func rowCandidates(l db.ArtworkLookup) []artlookup.Candidate {
	var c []artlookup.Candidate
	if err := json.Unmarshal([]byte(l.Candidates), &c); err != nil || c == nil {
		return []artlookup.Candidate{}
	}
	return c
}

func (s *Server) resultViews(ctx context.Context, rows []db.ArtworkLookup) ([]artworkResultView, error) {
	var ids []any
	for _, l := range rows {
		for _, f := range l.FileIDs {
			ids = append(ids, f)
		}
	}
	files := map[string]artworkResultFile{}
	if len(ids) > 0 {
		recs, err := s.store.SearchFiles(ctx, "id IN ("+sqlPlaceholders(len(ids))+")", ids, "", len(ids), 0)
		if err != nil {
			return nil, err
		}
		for _, f := range recs {
			v := artworkResultFile{ID: f.ID, Title: f.Title, Artist: f.Artist, Album: f.Album, Genre: f.Genre, Date: f.Date}
			if f.Audio != nil {
				v.Track, v.HasCover = f.Audio.Track, f.Audio.HasCover
				v.MusicBrainzReleaseGroupID, v.ITunesCollectionID = f.Audio.MusicBrainzReleaseGroupID, f.Audio.ITunesCollectionID
			}
			files[f.ID] = v
		}
	}
	out := make([]artworkResultView, 0, len(rows))
	for _, l := range rows {
		v := artworkResultView{
			ID: l.ID, Library: l.Library, State: l.State, Tier: l.Tier, Artist: l.Artist, Album: l.Album,
			Title: l.Title, Single: l.Album == "", Applied: l.Applied, Run: l.Run,
			LookedUpAt: l.LookedUpAt, ExpiresAt: l.ExpiresAt, Fill: l.Fill, Error: l.Error,
			Candidates: []artworkResultCandidate{}, Files: []artworkResultFile{},
		}
		for _, c := range rowCandidates(l) {
			v.Candidates = append(v.Candidates, artworkResultCandidate{Candidate: c, Tier: tierOf(c.Score)})
		}
		for _, f := range l.FileIDs {
			if fv, ok := files[f]; ok {
				v.Files = append(v.Files, fv)
			}
		}
		out = append(out, v)
	}
	return out, nil
}

type artworkResultsPage struct {
	Rows   []artworkResultView `json:"rows"`
	Total  int                 `json:"total"`
	Limit  int                 `json:"limit"`
	Offset int                 `json:"offset"`
}

const maxArtworkResultsPage = 200

// resultsScope narrows the caller's writable libraries to ?library=, which
// must be one of them (else nothing matches).
func (s *Server) resultsScope(ctx context.Context, id identity, library string) ([]string, error) {
	libs, err := s.artworkWritableLibraries(ctx, id)
	if err != nil || library == "" {
		return libs, err
	}
	if libs == nil || slices.Contains(libs, library) {
		return []string{library}, nil
	}
	return []string{}, nil
}

func validArtworkState(st string) bool {
	return st == "" || slices.Contains(db.ArtworkStates, st)
}

// handleArtworkResults lists one page of rows.
func (s *Server) handleArtworkResults(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	st := q.Get("state")
	if !validArtworkState(st) {
		jsonError(w, http.StatusBadRequest, "state must be one of "+strings.Join(db.ArtworkStates, ", "))
		return
	}
	limit, offset := 50, 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxArtworkResultsPage {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("limit must be 1 to %d", maxArtworkResultsPage))
			return
		}
		limit = n
	}
	if v := q.Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			jsonError(w, http.StatusBadRequest, "offset must be 0 or more")
			return
		}
		offset = n
	}
	libs, err := s.resultsScope(ctx, caller(r), q.Get("library"))
	if err != nil {
		s.internalError(w, err)
		return
	}
	var only []int64
	if v := q.Get("rows"); v != "" {
		for _, part := range strings.Split(v, ",") {
			n, err := strconv.ParseInt(part, 10, 64)
			if err != nil || len(only) == maxArtworkResultsPage {
				jsonError(w, http.StatusBadRequest, fmt.Sprintf("rows must be up to %d row ids", maxArtworkResultsPage))
				return
			}
			only = append(only, n)
		}
	}
	rows, total, err := s.store.ListArtworkLookups(ctx, db.ArtworkLookupFilter{
		State: st, Run: q.Get("run"), IDs: only, Libraries: libs, Now: time.Now().Unix(), Limit: limit, Offset: offset,
	})
	if err != nil {
		s.internalError(w, err)
		return
	}
	views, err := s.resultViews(ctx, rows)
	if err != nil {
		s.internalError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, artworkResultsPage{Rows: views, Total: total, Limit: limit, Offset: offset})
}

// handleArtworkResultsCount is the sidebar's count: rows waiting for a
// decision in libraries the caller can write. One indexed query.
func (s *Server) handleArtworkResultsCount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	libs, err := s.artworkWritableLibraries(ctx, caller(r))
	if err != nil {
		s.internalError(w, err)
		return
	}
	n, err := s.store.CountArtworkLookupsInReview(ctx, libs, time.Now().Unix())
	if err != nil {
		s.internalError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]int{"review": n})
}

// writableRows reads the live rows among ids that the caller can write.
func (s *Server) writableRows(ctx context.Context, id identity, ids []int64) ([]db.ArtworkLookup, error) {
	rows, err := s.store.GetArtworkLookups(ctx, ids, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	out := rows[:0]
	for _, l := range rows {
		if id.canWrite(l.Library) {
			out = append(out, l)
		}
	}
	return out, nil
}

type artworkIDsRequest struct {
	IDs []int64 `json:"ids"`
}

// handleArtworkResultsSkip marks rows waiting for review as skipped. Rows
// that are not in review, not live or not the caller's to write are left
// alone, and the answer says how many were skipped.
func (s *Server) handleArtworkResultsSkip(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req artworkIDsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.IDs) == 0 {
		jsonError(w, http.StatusBadRequest, "ids: a non-empty list of result ids")
		return
	}
	rows, err := s.writableRows(ctx, caller(r), req.IDs)
	if err != nil {
		s.internalError(w, err)
		return
	}
	n := 0
	for _, l := range rows {
		if l.State != db.ArtworkStateReview {
			continue
		}
		if err := s.store.SetArtworkLookupState(ctx, l.ID, db.ArtworkStateSkipped, -1); err != nil {
			s.internalError(w, err)
			return
		}
		n++
	}
	writeJSON(w, map[string]int{"skipped": n})
}

// handleArtworkResultsClear deletes rows, by id or every row in one state,
// among those the caller can write. A cleared file can be looked up again
// by the next run without "again".
func (s *Server) handleArtworkResultsClear(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := caller(r)
	q := r.URL.Query()
	idsParam, st := q.Get("ids"), q.Get("state")
	if (idsParam == "") == (st == "") {
		jsonError(w, http.StatusBadRequest, "give either ids or state")
		return
	}
	var drop []int64
	if idsParam != "" {
		var ids []int64
		for _, p := range strings.Split(idsParam, ",") {
			n, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
			if err != nil {
				jsonError(w, http.StatusBadRequest, "ids: a comma list of result ids")
				return
			}
			ids = append(ids, n)
		}
		rows, err := s.writableRows(ctx, id, ids)
		if err != nil {
			s.internalError(w, err)
			return
		}
		for _, l := range rows {
			drop = append(drop, l.ID)
		}
	} else {
		if !validArtworkState(st) {
			jsonError(w, http.StatusBadRequest, "state must be one of "+strings.Join(db.ArtworkStates, ", "))
			return
		}
		libs, err := s.artworkWritableLibraries(ctx, id)
		if err != nil {
			s.internalError(w, err)
			return
		}
		rows, _, err := s.store.ListArtworkLookups(ctx, db.ArtworkLookupFilter{
			State: st, Libraries: libs, Now: time.Now().Unix(), Limit: db.MaxArtworkLookupFiles,
		})
		if err != nil {
			s.internalError(w, err)
			return
		}
		for _, l := range rows {
			drop = append(drop, l.ID)
		}
	}
	n, err := s.store.DeleteArtworkLookups(ctx, drop)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, map[string]int64{"removed": n})
}

// --- Apply chosen ---------------------------------------------------------------

type artworkChoice struct {
	Row       int64 `json:"row"`
	Candidate int   `json:"candidate"`
}

type artworkResultsApplyRequest struct {
	Choices []artworkChoice `json:"choices"`
	// Fill and Replace as on the one-file apply: an explicit choice may
	// replace a picture and, with Replace, present field values.
	Fill    []string `json:"fill"`
	Replace []string `json:"replace"`
}

// maxArtworkChoices bounds one Apply chosen: a page's worth of decisions.
const maxArtworkChoices = 500

type resolvedChoice struct {
	row  db.ArtworkLookup
	cand artlookup.Candidate
	idx  int
}

// handleArtworkResultsApply applies the chosen candidates as a small run in
// the one artwork slot (202 with the job), through the same gates, the same
// write sequence and the same guard as every apply. Unlike a lookup run it
// ignores has_cover: an explicit choice may replace a picture, the one-file
// rule. Gate order: body (400), rows the caller can write (404 for any
// other), candidate index (400), the switch and fill (409/422), replace
// (400), interlock and slot (409).
func (s *Server) handleArtworkResultsApply(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := caller(r)
	var req artworkResultsApplyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Choices) == 0 {
		jsonError(w, http.StatusBadRequest, "choices: a non-empty list of {row, candidate}")
		return
	}
	if len(req.Choices) > maxArtworkChoices {
		jsonError(w, http.StatusUnprocessableEntity, fmt.Sprintf("at most %d choices at once", maxArtworkChoices))
		return
	}
	ids := make([]int64, len(req.Choices))
	for i, c := range req.Choices {
		ids[i] = c.Row
	}
	rows, err := s.writableRows(ctx, id, ids)
	if err != nil {
		s.internalError(w, err)
		return
	}
	byID := map[int64]db.ArtworkLookup{}
	for _, l := range rows {
		byID[l.ID] = l
	}
	var choices []resolvedChoice
	var libs []string
	seen := map[int64]bool{}
	files := 0
	for _, c := range req.Choices {
		l, ok := byID[c.Row]
		if !ok {
			jsonError(w, http.StatusNotFound, fmt.Sprintf("result %d not found (cleared, expired, or not yours to change)", c.Row))
			return
		}
		cands := rowCandidates(l)
		if c.Candidate < 0 || c.Candidate >= len(cands) {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("result %d has no candidate %d", c.Row, c.Candidate))
			return
		}
		if seen[c.Row] {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("result %d is chosen twice", c.Row))
			return
		}
		seen[c.Row] = true
		files += len(l.FileIDs)
		choices = append(choices, resolvedChoice{row: l, cand: cands[c.Candidate], idx: c.Candidate})
		if !slices.Contains(libs, l.Library) {
			libs = append(libs, l.Library)
		}
	}
	client, fill, ok := s.artworkLookup(w, r, req.Fill)
	if !ok {
		return
	}
	for _, name := range req.Replace {
		if !slices.Contains(artworkTagFields, name) || !slices.Contains(fill, name) {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("replace: %q is not a field being filled (one of %s)", name, strings.Join(artworkTagFields, ", ")))
			return
		}
	}
	if e := s.artworkInterlock(libs); e != nil {
		s.fail(w, e)
		return
	}
	res := artworkRunResult{Run: db.NewID(), Mode: artworkModeApply, Files: files, Groups: len(choices)}
	runCtx, ok := s.artworkRuns.begin(s.ctx, &res, len(choices), libs, actorOf(id))
	if !ok {
		jsonError(w, http.StatusConflict, "an artwork lookup run is already in progress")
		return
	}
	go s.runArtworkApply(runCtx, id, s.protection(r), client, choices, fill, req.Replace, res)
	w.WriteHeader(http.StatusAccepted)
	job, _ := s.artworkRuns.status()
	writeJSON(w, job)
}

// rowWants narrows an Apply chosen to what the row's lookup was asked to
// fill. A field named in replace is a later, explicit choice and is written
// even if the lookup left it unticked.
func rowWants(fill, row, replace []string) []string {
	if row == nil {
		return fill
	}
	out := []string{}
	for _, f := range fill {
		if slices.Contains(row, f) || slices.Contains(replace, f) {
			out = append(out, f)
		}
	}
	return out
}

// runArtworkApply applies each choice: the switch re-read per row, the
// picture downloaded once per row, each file through applyCandidate.
func (s *Server) runArtworkApply(ctx context.Context, id identity, protect tagwrite.Protection, client *artlookup.Client,
	choices []resolvedChoice, fill, replace []string, tally artworkRunResult) {

	var runErr error
	publish := func(done int) {
		s.artworkRuns.update(func(j *artworkJob) { r := tally; j.Result = &r })
		s.artworkRuns.progress(done, "")
	}
	rest := func(from int, reason string) {
		for _, c := range choices[from:] {
			for _, f := range c.row.FileIDs {
				tally.NotReached++
				s.artworkRuns.notApplied(f, reason)
			}
		}
	}
	for i, c := range choices {
		if ctx.Err() != nil {
			rest(i, "not reached: the run was cancelled")
			break
		}
		on, rowFill := s.lookupAllowed(ctx, rowWants(fill, c.row.Fill, replace))
		if ctx.Err() != nil {
			rest(i, "not reached: the run was cancelled")
			break
		}
		if !on {
			tally.Stopped = artworkStopTurnedOff
			tally.Message = turnedOffStop(tally.LookedUp, tally.Files)
			rest(i, "not reached: lookups were turned off")
			break
		}
		var targets []*writeTarget
		for _, f := range c.row.FileIDs {
			t, e := s.artworkTarget(ctx, id, f)
			if e != nil {
				tally.Refused++
				s.artworkRuns.notApplied(f, "refused: "+e.Error())
				continue
			}
			targets = append(targets, t)
		}
		tally.LookedUp += len(c.row.FileIDs)
		if len(targets) == 0 {
			publish(i + 1)
			continue
		}
		done, err := s.applyToTargets(ctx, client, targets, c.cand, rowFill, replace, protect, &tally, tally.LookedUp, tally.Files)
		if len(done) > 0 {
			tally.Applied++
			// The files missed leave the row, keeping the state they were
			// in, before the row is marked applied.
			if missed := without(c.row.FileIDs, done); len(missed) > 0 {
				rest := c.row
				rest.FileIDs = missed
				if _, err := s.store.PutArtworkLookup(context.WithoutCancel(ctx), rest); err != nil {
					slog.Warn("storing the files an artwork choice missed failed", "row", c.row.ID, "err", err)
				}
			}
			if err := s.store.SetArtworkLookupState(context.WithoutCancel(ctx), c.row.ID, db.ArtworkStateApplied, c.idx); err != nil {
				slog.Warn("recording an applied artwork choice failed", "row", c.row.ID, "err", err)
			}
		}
		if err != nil {
			reason := "not reached: the run stopped"
			if !errors.Is(err, errRunStopped) {
				runErr = err
				reason = "not reached: the run stopped on a guard trip"
			}
			rest(i+1, reason)
			publish(i + 1)
			break
		}
		publish(i + 1)
	}
	s.artworkRuns.update(func(j *artworkJob) { r := tally; j.Result = &r })
	s.artworkRuns.finish(runErr)
}

// --- one file and its row -------------------------------------------------------

// artworkRowRef tells the one-file dialog it is looking at a stored row.
type artworkRowRef struct {
	ID         int64  `json:"id"`
	State      string `json:"state"`
	Applied    int    `json:"applied"`
	LookedUpAt int64  `json:"looked_up_at"`
	ExpiresAt  int64  `json:"expires_at"`
}

// replaceFileRow stores a fresh one-file lookup in place of the file's row
// (Revision §5: Search again replaces the row). A file in a group row is
// taken out of it into its own; a file with no row gets none.
func (s *Server) replaceFileRow(ctx context.Context, old *db.ArtworkLookup, f *search.Result, q artlookup.Query, res artlookup.Result) (*db.ArtworkLookup, error) {
	if old == nil || (len(res.Candidates) == 0 && len(res.Errors) > 0) {
		return nil, nil
	}
	cands := res.Candidates
	if cands == nil {
		cands = []artlookup.Candidate{}
	}
	b, _ := json.Marshal(cands)
	now := time.Now().Unix()
	row := db.ArtworkLookup{
		Library: f.Library, GroupKey: groupKey(f.Library, q), Artist: q.Artist, State: db.ArtworkStateReview,
		Candidates: string(b), Applied: -1, LookedUpAt: now,
		ExpiresAt: now + int64(s.store.ArtworkLookupKeepDays(ctx))*86400, FileIDs: []string{f.ID},
	}
	if len(cands) == 0 {
		row.State = db.ArtworkStateNothing
	}
	if q.Single() {
		row.Title = q.Title
	} else {
		row.Album = q.Album
	}
	id, err := s.store.PutArtworkLookup(ctx, row)
	if err != nil {
		return nil, err
	}
	row.ID = id
	return &row, nil
}

// recordOneFileApply marks the file's row applied after a one-file apply.
// A file sharing a group row is taken out into its own row, since the
// decision was about that file only. A file with no row is left without.
func (s *Server) recordOneFileApply(ctx context.Context, fileID string, ref candidateRef) {
	old, err := s.store.ArtworkLookupForFile(ctx, fileID, time.Now().Unix())
	if err != nil || old == nil {
		return
	}
	cands := rowCandidates(*old)
	idx := slices.IndexFunc(cands, func(c artlookup.Candidate) bool {
		return c.Source == ref.Source && c.ID == ref.ID && c.ImageURL == ref.ImageURL
	})
	if idx < 0 {
		cands = append(cands, artlookup.Candidate{Source: ref.Source, ID: ref.ID, ImageURL: ref.ImageURL,
			ThumbURL: ref.Thumb, WriteAlbum: ref.Album, Album: ref.Name, Genre: ref.Genre, Year: ref.Year,
			Artist: ref.Artist, Kind: ref.Kind, Score: ref.Score})
		idx = len(cands) - 1
	}
	if len(old.FileIDs) == 1 && old.FileIDs[0] == fileID && idx < len(rowCandidates(*old)) {
		err = s.store.SetArtworkLookupState(ctx, old.ID, db.ArtworkStateApplied, idx)
	} else {
		row := *old
		b, _ := json.Marshal(cands)
		row.Candidates, row.State, row.Applied, row.FileIDs = string(b), db.ArtworkStateApplied, idx, []string{fileID}
		_, err = s.store.PutArtworkLookup(ctx, row)
	}
	if err != nil {
		slog.Warn("recording a one-file artwork apply on its result row failed", "file", fileID, "err", err)
	}
}

// --- artwork_prune ----------------------------------------------------------------

// artworkPruneFreq: daily, like history_prune; rows expire in days, and the
// read paths already hide expired and orphaned rows.
var artworkPruneFreq = historyPruneFreq

func (m *maintenance) runArtworkPrune(ctx context.Context) error {
	_, err := m.srv.pruneArtworkLookups(ctx, m.now())
	return err
}

// pruneArtworkLookups deletes expired rows, rows whose files are all gone
// and, past the 20,000-file cap, the oldest rows. Local housekeeping: it
// makes no request to any catalog, so it runs whether lookups are on or
// off. Shared by the scheduled job and by PATCH /api/setup when the
// retention changes.
func (s *Server) pruneArtworkLookups(ctx context.Context, now time.Time) (int64, error) {
	return s.store.PruneArtworkLookups(ctx, now.Unix(), db.MaxArtworkLookupFiles)
}
