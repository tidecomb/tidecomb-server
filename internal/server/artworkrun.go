package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// Online artwork lookup over many files (TC-0228 stage 5):
//
//	POST   /api/artwork/lookups/summary  what a run over a selection would do, and how long
//	POST   /api/artwork/lookups          start one: {selector, accept, fill, again}
//	GET    /api/artwork/lookups          the current or last run (poll)
//	DELETE /api/artwork/lookups          cancel it
//
// A run takes the art-less audio files in the selection that the caller can
// write (Revision §2: replacing art in bulk is not offered), leaves out
// files that already have a results row unless "again" (Revision §5), groups
// them (an album group by album artist, else artist, + album; a single, a
// placeholder album, by artist + title), and looks each group up with
// Lookup.Group. A group whose best candidate reaches the tier is applied
// file by file through applyCandidate, the one-file apply's write
// sequence with its guard, after the picture is downloaded once for the
// group. Every group becomes a results row (artworkresults.go).
//
// Stops, in Revision §5's terms: the switch is re-read before every group,
// so turning lookups off stops the next request; a catalog still refusing
// after the backoff stops the run; both are stops, not failures, and
// everything applied stays applied. A guard trip is a failure: it stops the
// run with the difference.

// artworkGroup is one lookup: the files and what is sent for them.
type artworkGroup struct {
	key     string
	library string
	query   artlookup.Query
	files   []string
}

// artworkPlan is a selection resolved into groups, with the tally of what
// was left out.
type artworkPlan struct {
	res    artworkRunResult
	groups []artworkGroup
	libs   []string
	// lookedUp is the rows holding the files left out as already looked up.
	lookedUp []artworkLookedUpRow
}

// artworkLookedUpRow says where some of a selection's left-out files are on
// the Album art page. Files in one album share a row, so the rows (what the
// page and its count show) can be fewer than the files.
type artworkLookedUpRow struct {
	Row   int64  `json:"row"`
	State string `json:"state"`
	Files int    `json:"files"` // how many of the selection it holds
}

// groupKey groups files as the companion's plan did: one album per library
// and artist, or one single per artist and title.
func groupKey(library string, q artlookup.Query) string {
	if q.Single() {
		return library + "\x1fs\x1f" + artlookup.Normalize(q.Artist) + "\x1f" + artlookup.Normalize(q.Title)
	}
	return library + "\x1fa\x1f" + artlookup.Normalize(q.Artist) + "\x1f" + artlookup.Normalize(q.Album)
}

// fileQuery is what a file's record lets a lookup send (lookupQuery's rule,
// from the index document).
func fileQuery(f db.File) artlookup.Query {
	q := artlookup.Query{Album: f.Album, Title: f.Title, Artist: f.Artist}
	if !q.Single() && !artlookup.IsPlaceholder(f.AlbumArtist) {
		q.Artist = f.AlbumArtist
	}
	if f.Audio != nil {
		q.ITunesID, q.MusicBrainzID = f.Audio.ITunesCollectionID, f.Audio.MusicBrainzReleaseGroupID
	}
	return q
}

func isAudioFile(f db.File, lib *config.Library) bool {
	k := config.NormalizeType(config.MediaType(f.Type))
	if k == "" && lib != nil {
		k = config.NormalizeType(lib.Type)
	}
	return k == config.MediaTypeAudio
}

// planArtworkLookup resolves a selection: art-less audio the caller can
// write, not already looked up (unless again), grouped.
func (s *Server) planArtworkLookup(ctx context.Context, id identity, files []db.File, again bool) (artworkPlan, error) {
	p := artworkPlan{res: artworkRunResult{Mode: artworkModeLookup, Selected: len(files)}}
	libs := map[string]*config.Library{}
	var candidates []db.File
	for _, f := range files {
		lib, ok := libs[f.Library]
		if !ok {
			l, err := s.library(ctx, f.Library)
			if err == nil {
				lib = l
			}
			libs[f.Library] = lib
		}
		switch {
		case !isAudioFile(f, lib):
			p.res.NotAudio++
		case f.Audio != nil && f.Audio.HasCover:
			p.res.HasArtwork++
		case lib == nil || !id.canWrite(f.Library):
			p.res.OtherLibraries++
		default:
			candidates = append(candidates, f)
		}
	}
	if !again && len(candidates) > 0 {
		ids := make([]string, len(candidates))
		for i, f := range candidates {
			ids[i] = f.ID
		}
		seen, err := s.store.ArtworkLookedUp(ctx, ids, time.Now().Unix())
		if err != nil {
			return p, err
		}
		kept := candidates[:0]
		at := map[int64]int{}
		for _, f := range candidates {
			if row, ok := seen[f.ID]; ok {
				p.res.AlreadyLookedUp++
				i, ok := at[row.Row]
				if !ok {
					i = len(p.lookedUp)
					at[row.Row] = i
					p.lookedUp = append(p.lookedUp, artworkLookedUpRow{Row: row.Row, State: row.State})
				}
				p.lookedUp[i].Files++
				continue
			}
			kept = append(kept, f)
		}
		candidates = kept
	}
	index := map[string]int{}
	used := map[string]bool{}
	for _, f := range candidates {
		q := fileQuery(f)
		k := groupKey(f.Library, q)
		i, ok := index[k]
		if !ok {
			i = len(p.groups)
			index[k] = i
			p.groups = append(p.groups, artworkGroup{key: k, library: f.Library, query: q})
		}
		g := &p.groups[i]
		g.files = append(g.files, f.ID)
		if g.query.ITunesID == "" {
			g.query.ITunesID = q.ITunesID
		}
		if g.query.MusicBrainzID == "" {
			g.query.MusicBrainzID = q.MusicBrainzID
		}
		if !used[f.Library] {
			used[f.Library] = true
			p.libs = append(p.libs, f.Library)
		}
	}
	p.res.Files = len(candidates)
	p.res.Groups = len(p.groups)
	return p, nil
}

type artworkLookupRequest struct {
	Selector selector `json:"selector"`
	// Accept is the auto-apply tier: exact (the default for many files),
	// compilation, best or ask (apply nothing, only fill the results).
	Accept string `json:"accept"`
	// Fill narrows what is filled, as on the one-file apply: absent means
	// everything the admin allows, [] the picture only.
	Fill  []string `json:"fill"`
	Again bool     `json:"again"`
}

func (req *artworkLookupRequest) tier() (artlookup.Tier, error) {
	if req.Accept == "" {
		return artlookup.TierExact, nil
	}
	return artlookup.ParseTier(req.Accept)
}

// resolveArtworkLookup decodes and plans a request; code != 0 is a refusal
// already decided.
func (s *Server) resolveArtworkLookup(r *http.Request) (req artworkLookupRequest, p artworkPlan, tier artlookup.Tier, code int, msg string) {
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return req, p, "", http.StatusBadRequest, "invalid JSON body"
	}
	tier, err := req.tier()
	if err != nil {
		return req, p, "", http.StatusBadRequest, err.Error()
	}
	files, capped, code, msg := s.filesForSelector(r.Context(), caller(r), req.Selector)
	if code != 0 {
		return req, p, "", code, msg
	}
	if capped {
		return req, p, "", http.StatusUnprocessableEntity,
			fmt.Sprintf("selection too large (over %d files): narrow the filter", maxBatch)
	}
	p, err = s.planArtworkLookup(r.Context(), caller(r), files, req.Again)
	if err != nil {
		return req, p, "", http.StatusInternalServerError, "internal error"
	}
	p.res.Accept = string(tier)
	return req, p, tier, 0, ""
}

// artworkLookupSummary is what the dialog shows before Start.
type artworkLookupSummary struct {
	artworkRunResult
	Singles         int   `json:"singles"`
	EstimateSeconds int64 `json:"estimate_seconds"`
	// LookedUpRows locates the already_looked_up files.
	LookedUpRows []artworkLookedUpRow `json:"looked_up_rows,omitempty"`
}

// handleArtworkLookupSummary previews a run without asking any catalog.
// It sends nothing, so it is answered even while lookups are off (the page
// says so); starting is what the switch refuses.
func (s *Server) handleArtworkLookupSummary(w http.ResponseWriter, r *http.Request) {
	_, p, _, code, msg := s.resolveArtworkLookup(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	out := artworkLookupSummary{artworkRunResult: p.res, EstimateSeconds: int64(len(p.groups)) * lookupSecondsPerGroup,
		LookedUpRows: p.lookedUp}
	for _, g := range p.groups {
		if g.query.Single() {
			out.Singles++
		}
	}
	writeJSON(w, out)
}

// handleArtworkLookupStart starts a run and answers 202 with it. Gate
// order: body and selection (400/403/422), the lookup switch and fill
// (409/422), nothing to do (422), a scan or conversion in a library the run
// would write (409), one run at a time (409).
func (s *Server) handleArtworkLookupStart(w http.ResponseWriter, r *http.Request) {
	req, p, tier, code, msg := s.resolveArtworkLookup(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	client, fill, ok := s.artworkLookup(w, r, req.Fill)
	if !ok {
		return
	}
	if len(p.groups) == 0 {
		jsonError(w, http.StatusUnprocessableEntity, "nothing to look up: "+nothingToLookUp(p.res))
		return
	}
	if e := s.artworkInterlock(p.libs); e != nil {
		s.fail(w, e)
		return
	}
	p.res.Run = db.NewID()
	res := p.res
	id := caller(r)
	ctx, ok := s.artworkRuns.begin(s.ctx, &res, len(p.groups), p.libs, actorOf(id))
	if !ok {
		jsonError(w, http.StatusConflict, "an artwork lookup run is already in progress")
		return
	}
	slog.Info("artwork lookup run started", "run", res.Run, "groups", len(p.groups), "files", res.Files,
		"accept", tier, "user", id.username)
	go s.runArtworkLookup(ctx, id, s.protection(r), client, p.groups, tier, fill, res)
	w.WriteHeader(http.StatusAccepted)
	job, _ := s.artworkRuns.status()
	writeJSON(w, job)
}

func nothingToLookUp(r artworkRunResult) string {
	var parts []string
	add := func(n int, what string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, what))
		}
	}
	add(r.HasArtwork, "already have artwork")
	add(r.NotAudio, "are not audio")
	add(r.OtherLibraries, "are in libraries you cannot change")
	add(r.AlreadyLookedUp, "were already looked up (see Album art, or look them up again)")
	if len(parts) == 0 {
		return "the selection is empty"
	}
	return "of the selection, " + strings.Join(parts, ", ")
}

// artworkInterlock refuses a run over a library being scanned or converted,
// as a batch transcription does: both re-read and rewrite the same records.
func (s *Server) artworkInterlock(libs []string) *apiError {
	for _, l := range libs {
		if s.scans.running(l) {
			return refuse(http.StatusConflict, fmt.Sprintf("library %s is being scanned: wait for it to finish", l))
		}
		if s.converts.runningFor(l) {
			return refuse(http.StatusConflict, fmt.Sprintf("library %s is being converted: wait for it to finish", l))
		}
	}
	return nil
}

// handleArtworkLookupStatus is the current or last run, for polling; a run
// the caller cannot see reads as idle (canSeeJob).
func (s *Server) handleArtworkLookupStatus(w http.ResponseWriter, r *http.Request) {
	job, ok := s.artworkRuns.status()
	if !ok || !canSeeJob(caller(r), job.Libraries) {
		writeJSON(w, artworkJob{State: transBatchStateIdle})
		return
	}
	writeJSON(w, job)
}

// handleArtworkLookupCancel stops the run: write access on every library it
// touches (canCancelJob), as a batch transcription's cancel.
func (s *Server) handleArtworkLookupCancel(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	if job, ok := s.artworkRuns.status(); ok {
		if !canSeeJob(id, job.Libraries) {
			writeJSON(w, artworkJob{State: transBatchStateIdle})
			return
		}
		if job.State == transBatchStateRunning && !canCancelJob(id, "artwork", job.Libraries) {
			jsonError(w, http.StatusForbidden, "write access required")
			return
		}
	}
	if s.artworkRuns.cancel() {
		slog.Info("artwork run cancelled", "user", id.username)
	}
	job, ok := s.artworkRuns.status()
	if !ok {
		job = artworkJob{State: transBatchStateIdle}
	}
	writeJSON(w, job)
}

// --- the catalogs, replaceable in tests ---------------------------------------

// newArtLookup is a run's Lookup on the shared client; a test's
// artworkSources replaces the sources (no network, no 3 s pacing).
func (s *Server) newArtLookup(c *artlookup.Client) *artlookup.Lookup {
	if s.artworkSources != nil {
		return &artlookup.Lookup{Sources: s.artworkSources()}
	}
	return artlookup.NewLookup(c)
}

func (s *Server) fetchPicture(ctx context.Context, c *artlookup.Client, url string) (artlookup.Picture, error) {
	if s.artworkPicture != nil {
		return s.artworkPicture(ctx, url)
	}
	return c.Picture(ctx, url)
}

// lookupAllowed is the switch and the fill ceiling as a run re-reads them
// before each group: off stops the run, and a ceiling the admin narrowed
// mid-run narrows what the rest fills.
func (s *Server) lookupAllowed(ctx context.Context, fill []string) (bool, []string) {
	if !s.store.ArtworkLookupEnabled(ctx) {
		return false, nil
	}
	allowed := s.store.ArtworkLookupFill(ctx)
	out := []string{}
	for _, f := range allowed {
		for _, want := range fill {
			if f == want {
				out = append(out, f)
				break
			}
		}
	}
	return true, out
}

// --- the worker ---------------------------------------------------------------

// artworkTarget resolves one file for writing and passes every gate the
// one-file apply checks before it downloads anything.
func (s *Server) artworkTarget(ctx context.Context, id identity, fileID string) (*writeTarget, *apiError) {
	rec, err := s.recordByID(ctx, fileID)
	if err != nil {
		return nil, refuse(http.StatusNotFound, "no longer indexed")
	}
	t, e := s.writeAccess(ctx, id, rec)
	if e != nil {
		return nil, e
	}
	if e := coverKind(t); e != nil {
		return nil, e
	}
	if e := s.coverWritable(t); e != nil {
		return nil, e
	}
	return t, nil
}

func candidateToRef(fileID string, c artlookup.Candidate) candidateRef {
	return candidateRef{File: fileID, Issued: time.Now().Unix(), Source: c.Source, ID: c.ID, ImageURL: c.ImageURL,
		Album: c.WriteAlbum, Genre: c.Genre, Year: c.Year}
}

// errRunStopped ends a run's loop without failing it (rate limit, switch
// off, cancel); the result says which.
var errRunStopped = errors.New("stopped")

// applyToTargets downloads c's picture once and applies it to each target.
// It returns the files written, and errRunStopped (rate limit or
// cancel, already recorded in tally) or a guard error that fails the run.
func (s *Server) applyToTargets(ctx context.Context, client *artlookup.Client, targets []*writeTarget,
	c artlookup.Candidate, fill, replace []string, protect tagwrite.Protection, tally *artworkRunResult, doneFiles, totalFiles int) ([]string, error) {

	pic, err := s.fetchPicture(ctx, client, c.ImageURL)
	if err != nil {
		var rl *artlookup.RateLimitError
		switch {
		case ctx.Err() != nil:
			for _, t := range targets {
				tally.NotReached++
				s.artworkRuns.notApplied(t.f.ID, "not reached: the run was cancelled")
			}
			return nil, errRunStopped
		case errors.As(err, &rl):
			tally.Stopped, tally.RateLimited = artworkStopRateLimit, rl.Host
			tally.Message = rateLimitStop(rl, doneFiles, totalFiles)
			for _, t := range targets {
				tally.NotReached++
				s.artworkRuns.notApplied(t.f.ID, "not applied: the picture could not be fetched (rate limit)")
			}
			return nil, errRunStopped
		}
		reason := "picture refused: " + err.Error()
		if !errors.Is(err, artlookup.ErrBadPicture) {
			reason = "picture could not be fetched: " + err.Error()
		}
		for _, t := range targets {
			tally.Refused++
			s.artworkRuns.notApplied(t.f.ID, reason)
		}
		return nil, nil
	}
	// From here files are being changed: a cancel stops between files,
	// never between two writes to one.
	wctx := context.WithoutCancel(ctx)
	var applied []string
	for _, t := range targets {
		if ctx.Err() != nil {
			tally.NotReached++
			s.artworkRuns.notApplied(t.f.ID, "not reached: the run was cancelled")
			continue
		}
		s.artworkRuns.update(func(j *artworkJob) { j.CurrentFile = t.f.ID })
		_, _, fe := s.applyCandidate(wctx, t, candidateToRef(t.f.ID, c), pic, fill, replace, protect)
		if fe != nil {
			if fe.guard != nil {
				tally.Guard = &artworkRunGuard{File: t.f.ID, Step: fe.guard.Step, Diff: fe.guard.Diff}
				s.artworkRuns.notApplied(t.f.ID, "guard tripped after writing the "+fe.guard.Step)
				return applied, fmt.Errorf("%s (file %s)", fe.err.Msg, t.f.ID)
			}
			tally.Refused++
			s.artworkRuns.notApplied(t.f.ID, "refused: "+fe.err.Error())
			continue
		}
		applied = append(applied, t.f.ID)
		tally.AppliedFiles++
	}
	return applied, nil
}

// without is all minus done, in all's order.
func without(all, done []string) []string {
	var out []string
	for _, f := range all {
		if !slices.Contains(done, f) {
			out = append(out, f)
		}
	}
	return out
}

// runArtworkLookup is the lookup run's loop, one group at a time.
func (s *Server) runArtworkLookup(ctx context.Context, id identity, protect tagwrite.Protection, client *artlookup.Client,
	groups []artworkGroup, tier artlookup.Tier, fill []string, tally artworkRunResult) {

	lookup := s.newArtLookup(client)
	keep := int64(s.store.ArtworkLookupKeepDays(context.WithoutCancel(ctx))) * 86400
	var runErr error
	publish := func(done int) {
		s.artworkRuns.update(func(j *artworkJob) { r := tally; j.Result = &r })
		s.artworkRuns.progress(done, "")
	}
	notReached := func(from int, reason string) {
		for _, g := range groups[from:] {
			for _, f := range g.files {
				tally.NotReached++
				s.artworkRuns.notApplied(f, reason)
			}
		}
	}

loop:
	for gi, g := range groups {
		if ctx.Err() != nil {
			notReached(gi, "not reached: the run was cancelled")
			break
		}
		on, groupFill := s.lookupAllowed(ctx, fill)
		if ctx.Err() != nil {
			notReached(gi, "not reached: the run was cancelled")
			break
		}
		if !on {
			tally.Stopped = artworkStopTurnedOff
			tally.Message = turnedOffStop(tally.LookedUp, tally.Files)
			notReached(gi, "not reached: lookups were turned off")
			break
		}

		// Every gate apply would refuse, before a request is spent.
		var targets []*writeTarget
		for _, f := range g.files {
			t, e := s.artworkTarget(ctx, id, f)
			if e == nil && t.f.HasCover {
				e = refuse(http.StatusConflict, "has artwork now")
			}
			if e != nil {
				tally.Refused++
				s.artworkRuns.notApplied(f, "refused: "+e.Error())
				continue
			}
			targets = append(targets, t)
		}
		if len(targets) == 0 {
			publish(gi + 1)
			continue
		}
		s.artworkRuns.update(func(j *artworkJob) { j.CurrentFile = targets[0].f.ID })

		res, err := lookup.Group(ctx, g.query)
		if err != nil {
			var rl *artlookup.RateLimitError
			switch {
			case ctx.Err() != nil:
				notReached(gi, "not reached: the run was cancelled")
			case errors.As(err, &rl):
				tally.Stopped, tally.RateLimited = artworkStopRateLimit, rl.Host
				tally.Message = rateLimitStop(rl, tally.LookedUp, tally.Files)
				notReached(gi, "not reached: "+catalogName(rl.Host)+" is refusing requests (rate limit)")
			default:
				// Lookup.Group returns only stop errors today; anything else
				// fails this group, not the run.
				tally.Failed++
				for _, t := range targets {
					s.artworkRuns.notApplied(t.f.ID, "lookup failed: "+err.Error())
				}
				publish(gi + 1)
				continue loop
			}
			break
		}
		fileIDs := make([]string, len(targets))
		for i, t := range targets {
			fileIDs[i] = t.f.ID
		}
		tally.LookedUp += len(targets)

		row := db.ArtworkLookup{
			Library: g.library, GroupKey: g.key, Artist: g.query.Artist, Tier: string(tier), Applied: -1,
			Run: tally.Run, FileIDs: fileIDs,
			// The run's choice, for Apply chosen later (an admin's narrower
			// ceiling is applied then, as now).
			Fill: append([]string{}, fill...),
		}
		if g.query.Single() {
			row.Title = g.query.Title
		} else {
			row.Album = g.query.Album
		}
		cands := res.Candidates
		if cands == nil {
			cands = []artlookup.Candidate{}
		}
		b, _ := json.Marshal(cands)
		row.Candidates = string(b)

		var stop error
		// unapplied is the rest of a group only partly written.
		var unapplied []string
		switch pick := res.Pick(tier); {
		case len(cands) == 0 && len(res.Errors) > 0:
			// The catalogs failed, which is not "nothing found": the row says
			// why and can be searched by hand, and the next run asks again.
			row.State, row.Error = db.ArtworkStateNothing, strings.Join(res.Errors, "; ")
			tally.Failed++
			slog.Warn("artwork lookup failed", "run", tally.Run, "file", fileIDs[0], "err", strings.Join(res.Detail, "; "))
			for _, f := range fileIDs {
				s.artworkRuns.notApplied(f, "lookup failed: "+row.Error)
			}
		case len(cands) == 0:
			row.State = db.ArtworkStateNothing
			tally.Nothing++
			for _, f := range fileIDs {
				s.artworkRuns.notApplied(f, "nothing found")
			}
		case pick == nil:
			row.State = db.ArtworkStateReview
			tally.Review++
			for _, f := range fileIDs {
				s.artworkRuns.notApplied(f, "to review: no candidate at or above the tier")
			}
		default:
			done, err := s.applyToTargets(ctx, client, targets, *pick, groupFill, nil, protect, &tally, tally.LookedUp, tally.Files)
			stop = err
			if len(done) > 0 {
				unapplied = without(fileIDs, done)
				row.FileIDs = done
				row.State, row.Applied = db.ArtworkStateApplied, 0 // Pick is the best, the first
				tally.Applied++
			} else {
				row.State = db.ArtworkStateReview
				tally.Review++
			}
		}
		now := time.Now().Unix()
		row.LookedUpAt, row.ExpiresAt = now, now+keep
		if _, err := s.store.PutArtworkLookup(context.WithoutCancel(ctx), row); err != nil {
			slog.Warn("storing an artwork lookup result failed", "run", tally.Run, "err", err)
		}
		// A file the apply missed has no artwork: it waits for a choice in a
		// row of its own, not under Applied with the others.
		if len(unapplied) > 0 {
			rest := row
			rest.State, rest.Applied, rest.FileIDs = db.ArtworkStateReview, -1, unapplied
			tally.Review++
			if _, err := s.store.PutArtworkLookup(context.WithoutCancel(ctx), rest); err != nil {
				slog.Warn("storing an artwork lookup result failed", "run", tally.Run, "err", err)
			}
		}
		if stop != nil {
			reason := "not reached: the run stopped"
			if !errors.Is(stop, errRunStopped) {
				runErr = stop
				reason = "not reached: the run stopped on a guard trip"
			}
			notReached(gi+1, reason)
			publish(gi + 1)
			break
		}
		publish(gi + 1)
	}

	s.artworkRuns.update(func(j *artworkJob) { r := tally; j.Result = &r })
	if runErr != nil {
		slog.Error("artwork lookup run stopped on a record guard trip", "run", tally.Run, "err", runErr)
	} else if tally.Stopped != "" {
		slog.Warn("artwork lookup run stopped", "run", tally.Run, "reason", tally.Stopped, "host", tally.RateLimited)
	}
	s.artworkRuns.finish(runErr)
}
