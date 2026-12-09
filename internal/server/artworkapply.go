package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
	"github.com/tidecomb/tidecomb-server/internal/catalogid"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// Online artwork lookup for one file (TC-0228 stage 4):
//
//	GET  /api/files/{id}/artwork/candidates  look the file up, synchronously
//	POST /api/files/{id}/artwork/apply       apply one candidate
//
// One file always looks up, whether or not it has artwork, and applying
// replaces its picture (Revision §2): the point of a one-file lookup is
// usually a picture that is wrong. A file with two or more pictures is
// still refused, as PUT .../artwork refuses it.
//
// Apply writes through the same cores as the API's own writes
// (writeTagPatch, coverWritable/embedCover in artwork.go, the gates in
// writegate.go), never by looping back over HTTP, so a lookup passes every
// gate a hand edit does. Its order is fixed: fetch and check the picture
// (nothing is written if it is refused), then the fields, then the
// picture, then the catalog id; after each write the record is re-read and
// guarded (recordGuard), and a trip stops the apply with the difference.

// --- the candidate reference -------------------------------------------------

// candidateRef is what a client hands back to apply a candidate: the values
// the candidates answer showed, signed by this server, so apply writes
// exactly what the user saw without keeping any state and without asking
// the catalog again. The signature also means a client cannot point the
// server's downloader at another URL or have it write values the lookup
// never produced: the allow-list would stop the first and the write gates
// the worst of the second, but neither is a client's to choose.
//
// Decided in stage 4, before stage 5 adds a results table: a ref is bound
// to one file, expires after candidateRefTTL, and dies with the process
// (the key is random per start). An expired ref is a 422 that tells the
// client to look the file up again.
type candidateRef struct {
	File     string `json:"f"`
	Issued   int64  `json:"t"`
	Source   string `json:"s"`
	ID       string `json:"i,omitempty"`
	ImageURL string `json:"u"`
	Album    string `json:"a,omitempty"` // Candidate.WriteAlbum
	Genre    string `json:"g,omitempty"`
	Year     string `json:"y,omitempty"`
	// How the candidate is shown, for a results row it is not already on
	// (one found by a custom search).
	Name   string  `json:"n,omitempty"` // the catalog's album name
	Artist string  `json:"r,omitempty"`
	Kind   string  `json:"k,omitempty"`
	Thumb  string  `json:"h,omitempty"`
	Score  float64 `json:"c,omitempty"`
}

const candidateRefTTL = 24 * time.Hour

var errBadRef = errors.New("this candidate reference is not valid for this file or has expired: look the file up again")

func newRefKey() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic("artwork lookup: no randomness for the candidate key: " + err.Error())
	}
	return k
}

func (s *Server) refMAC(payload string) []byte {
	m := hmac.New(sha256.New, s.artRefKey)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

func (s *Server) signRef(c candidateRef) string {
	b, _ := json.Marshal(c)
	p := base64.RawURLEncoding.EncodeToString(b)
	return p + "." + base64.RawURLEncoding.EncodeToString(s.refMAC(p))
}

func (s *Server) openRef(tok, fileID string, now time.Time) (candidateRef, error) {
	p, sig, ok := strings.Cut(tok, ".")
	if !ok {
		return candidateRef{}, errBadRef
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, s.refMAC(p)) {
		return candidateRef{}, errBadRef
	}
	b, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return candidateRef{}, errBadRef
	}
	var c candidateRef
	if err := json.Unmarshal(b, &c); err != nil || c.File != fileID {
		return candidateRef{}, errBadRef
	}
	if age := now.Sub(time.Unix(c.Issued, 0)); age < 0 || age > candidateRefTTL {
		return candidateRef{}, errBadRef
	}
	return c, nil
}

// --- what a file has now, and what a candidate would change -------------------

// The fill fields that are tags (db.ArtworkFillFields minus "ids").
var artworkTagFields = []string{"album", "genre", "date"}

// artworkCurrent is what the file holds now, for the fields a lookup fills.
type artworkCurrent struct {
	Album    string `json:"album"`
	Genre    string `json:"genre"`
	Date     string `json:"date"`
	HasCover bool   `json:"has_cover"`
	// The stored catalog ids, from the record's audio subdocument.
	MusicBrainzReleaseGroupID string `json:"musicbrainz_releasegroup_id,omitempty"`
	ITunesCollectionID        string `json:"itunes_collection_id,omitempty"`
}

func (c artworkCurrent) field(name string) string {
	switch name {
	case "album":
		return c.Album
	case "genre":
		return c.Genre
	case "date":
		return c.Date
	}
	return ""
}

func (c artworkCurrent) id(source string) string {
	switch source {
	case artlookup.SourceMusicBrainz:
		return c.MusicBrainzReleaseGroupID
	case artlookup.SourceITunes:
		return c.ITunesCollectionID
	}
	return ""
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (s *Server) artworkCurrent(ctx context.Context, f *search.Result) (artworkCurrent, error) {
	snap, err := s.snapRecord(ctx, f.ID)
	if err != nil {
		return artworkCurrent{}, err
	}
	return artworkCurrent{
		Album: deref(f.Album), Genre: deref(f.Genre), Date: deref(f.Date), HasCover: f.HasCover,
		MusicBrainzReleaseGroupID: snap["audio."+catalogid.FieldMusicBrainzReleaseGroup],
		ITunesCollectionID:        snap["audio."+catalogid.FieldITunesCollection],
	}, nil
}

// fillsWithoutReplace reports whether a lookup may fill field over current
// without the user ticking "replace" (Revision §3): album when empty or a
// placeholder ("Unknown Album"), genre when empty or a stand-in
// ("Unknown", "Other"), date when empty. Stage 5's bulk run uses the same
// rule and never replaces.
func fillsWithoutReplace(field, current string) bool {
	switch field {
	case "album":
		return artlookup.IsPlaceholder(current)
	case "genre":
		return artlookup.IsPlaceholderGenre(current)
	case "date":
		return strings.TrimSpace(current) == ""
	}
	return false
}

func refValue(c candidateRef, field string) string {
	switch field {
	case "album":
		return c.Album
	case "genre":
		return c.Genre
	case "date":
		return c.Year
	}
	return ""
}

func idField(source string) string {
	switch source {
	case artlookup.SourceMusicBrainz:
		return catalogid.FieldMusicBrainzReleaseGroup
	case artlookup.SourceITunes:
		return catalogid.FieldITunesCollection
	}
	return ""
}

// artworkChange is one field a candidate would write, beside the file's
// value. Fills is true when ticking the field is enough (the current value
// is missing or a placeholder); otherwise it is written only when the
// field is also in apply's replace. For "ids", Field names the record field
// (musicbrainz_releasegroup_id or itunes_collection_id) and Fills is always
// true: the id follows the picture, so applying a cover from another
// release replaces that source's stored id.
type artworkChange struct {
	Field   string `json:"field"`
	Current string `json:"current"`
	Value   string `json:"value"`
	Fills   bool   `json:"fills"`
}

// changes lists what applying c would write, for the fields in fill; a
// field whose value is already the candidate's, or that the candidate has
// no value for (genre from MusicBrainz), is left out.
func changes(cur artworkCurrent, c candidateRef, fill []string, idsWritable bool) []artworkChange {
	out := []artworkChange{}
	for _, f := range artworkTagFields {
		v := refValue(c, f)
		if !slices.Contains(fill, f) || v == "" || v == cur.field(f) {
			continue
		}
		out = append(out, artworkChange{Field: f, Current: cur.field(f), Value: v, Fills: fillsWithoutReplace(f, cur.field(f))})
	}
	if slices.Contains(fill, "ids") && idsWritable {
		if f := idField(c.Source); f != "" && catalogid.Valid(f, c.ID) && c.ID != cur.id(c.Source) {
			out = append(out, artworkChange{Field: f, Current: cur.id(c.Source), Value: c.ID, Fills: true})
		}
	}
	return out
}

// tierOf is the strictest auto-apply tier that would take a score without
// asking, or "" below the Best match floor.
func tierOf(score float64) artlookup.Tier {
	for _, t := range artlookup.Tiers {
		if t != artlookup.TierAsk && t.Accepts(score) {
			return t
		}
	}
	return ""
}

// --- GET /api/files/{id}/artwork/candidates ---------------------------------

type artworkCandidateView struct {
	// Ref is what apply takes: opaque, bound to this file, valid for a day
	// or until the server restarts.
	Ref string `json:"ref"`
	artlookup.Candidate
	Tier    artlookup.Tier  `json:"tier"`
	Changes []artworkChange `json:"changes"`
}

type artworkCandidatesView struct {
	File artworkCurrent `json:"file"`
	// Fill is what this server lets lookups fill (the admin's ceiling):
	// the fields a dialog offers, ticked.
	Fill       []string               `json:"fill"`
	Candidates []artworkCandidateView `json:"candidates"`
	// Skipped: the file has no artist (or, with a placeholder album, no
	// title) and no stored id, so nothing was sent.
	Skipped bool     `json:"skipped,omitempty"`
	Errors  []string `json:"errors,omitempty"`
	// Result is set when the answer is the file's stored results row
	// (stage 5): its candidates were found at LookedUpAt and no catalog
	// was asked now. ?fresh=1 asks the catalogs anyway and replaces it.
	Result *artworkRowRef `json:"result,omitempty"`
}

// lookupQuery is what a file's record lets a lookup send: artist, album,
// title, and its stored ids. A file with a real album is looked up under
// its album artist when it has one, as an album group would be; a single
// (empty or placeholder album) under its own artist.
func lookupQuery(f *search.Result, cur artworkCurrent) artlookup.Query {
	q := artlookup.Query{
		Album: deref(f.Album), Title: deref(f.Title), Artist: deref(f.Artist),
		ITunesID: cur.ITunesCollectionID, MusicBrainzID: cur.MusicBrainzReleaseGroupID,
	}
	if aa := deref(f.AlbumArtist); !q.Single() && !artlookup.IsPlaceholder(aa) {
		q.Artist = aa
	}
	return q
}

// lookupFailed answers an error from the catalogs: a rate limit that
// outlasted the backoff is 429 naming the host (nothing was changed; try
// later), anything else 502.
func lookupFailed(w http.ResponseWriter, err error) {
	var rl *artlookup.RateLimitError
	if errors.As(err, &rl) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		json.NewEncoder(w).Encode(map[string]string{
			"error":        rl.Host + " is refusing requests (rate limit); nothing was changed, try again later",
			"rate_limited": rl.Host,
		})
		return
	}
	jsonError(w, http.StatusBadGateway, "the catalogs could not be asked: "+err.Error())
}

// handleArtworkCandidates looks one audio file up in the catalogs and lists
// what each candidate would write. Gate order: read (fileByID), write
// access, the lookup switch and fill ceiling (artworkLookup: 409/422), then
// the file (audio, a format a cover can be written to, kid3 present) and
// every gate apply would refuse it at (coverWritable), so no request is
// spent on a file that cannot take the result.
// has_cover is ignored: one file always looks up.
// With ?artist= it is a custom search (artworksearch.go): only what that
// search found, and the file's results row is neither read nor written.
func (s *Server) handleArtworkCandidates(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	t, e := s.writeAccess(ctx, caller(r), f)
	if e != nil {
		s.fail(w, e)
		return
	}
	client, fill, ok := s.artworkLookup(w, r, nil)
	if !ok {
		return
	}
	var custom *artworkSearchTerms
	if q := r.URL.Query(); q.Has("artist") {
		custom = &artworkSearchTerms{Source: q.Get("source"), Artist: q.Get("artist"), Album: q.Get("album"), Title: q.Get("title")}
		if e := custom.check(); e != nil {
			s.fail(w, e)
			return
		}
	}
	// Every gate apply would fail is checked before a request is spent:
	// the kind and format, kid3, offline, trash, mount, two pictures.
	e = coverKind(t)
	if e == nil {
		e = s.coverWritable(t)
	}
	if e != nil {
		s.fail(w, e)
		return
	}
	cur, err := s.artworkCurrent(ctx, f)
	if err != nil {
		s.internalError(w, err)
		return
	}

	// A file with a results row is answered from it (Revision §5: no
	// re-asking within the retention), unless the user asks again.
	var row *db.ArtworkLookup
	if custom == nil {
		row, err = s.store.ArtworkLookupForFile(ctx, f.ID, time.Now().Unix())
		if err != nil {
			s.internalError(w, err)
			return
		}
	}
	var res artlookup.Result
	var from *artworkRowRef
	if custom != nil {
		res, err = s.newArtLookup(client).Manual(ctx, custom.Source, custom.Artist, custom.Album, custom.Title)
		if err != nil {
			if ctx.Err() == nil {
				lookupFailed(w, err)
			}
			return
		}
	} else if row != nil && row.Error == "" && r.URL.Query().Get("fresh") != "1" {
		res = artlookup.Result{Candidates: rowCandidates(*row)}
		from = &artworkRowRef{ID: row.ID, State: row.State, Applied: row.Applied, LookedUpAt: row.LookedUpAt, ExpiresAt: row.ExpiresAt}
	} else {
		q := lookupQuery(f, cur)
		res, err = s.newArtLookup(client).File(ctx, q)
		if err != nil {
			if ctx.Err() != nil {
				return // the caller left; nothing to answer
			}
			lookupFailed(w, err)
			return
		}
		fresh, err := s.replaceFileRow(ctx, row, f, q, res)
		if err != nil {
			s.internalError(w, err)
			return
		}
		if fresh != nil {
			from = &artworkRowRef{ID: fresh.ID, State: fresh.State, Applied: -1, LookedUpAt: fresh.LookedUpAt, ExpiresAt: fresh.ExpiresAt}
		}
	}
	now := time.Now().Unix()
	idsWritable := catalogid.Supported(f.Path)
	out := artworkCandidatesView{File: cur, Fill: fill, Candidates: []artworkCandidateView{},
		Skipped: res.Skipped, Errors: res.Errors, Result: from}
	for _, c := range res.Candidates {
		ref := candidateRef{File: f.ID, Issued: now, Source: c.Source, ID: c.ID, ImageURL: c.ImageURL,
			Album: c.WriteAlbum, Genre: c.Genre, Year: c.Year,
			Name: c.Album, Artist: c.Artist, Kind: c.Kind, Thumb: c.ThumbURL, Score: c.Score}
		out.Candidates = append(out.Candidates, artworkCandidateView{
			Ref: s.signRef(ref), Candidate: c, Tier: tierOf(c.Score),
			Changes: changes(cur, ref, fill, idsWritable),
		})
	}
	writeJSON(w, out)
}

// --- POST /api/files/{id}/artwork/apply -------------------------------------

type artworkApplyRequest struct {
	Ref string `json:"ref"`
	// Fill narrows what is filled (absent: everything the admin allows;
	// []: the picture only). Replace names the tag fields (album, genre,
	// date) whose present value the user chose to overwrite; each must
	// also be in fill.
	Fill    []string `json:"fill"`
	Replace []string `json:"replace"`
}

// artworkWrote is what an apply wrote, also on a failure part way.
type artworkWrote struct {
	Fields  []string `json:"fields"`
	Picture bool     `json:"picture"`
	IDs     []string `json:"ids"`
}

type artworkApplyResult struct {
	File  search.Result `json:"file"`
	Wrote artworkWrote  `json:"wrote"`
	// Kept: fields the candidate had a different value for, left alone
	// because the file's value is present and the field was not in replace.
	Kept []string `json:"kept"`
}

// applyFailure is an apply that stopped: the error, what had been written
// by then, and, for a guard trip, the step and the difference.
type applyFailure struct {
	Error string        `json:"error"`
	Wrote artworkWrote  `json:"wrote"`
	Guard *guardFailure `json:"guard,omitempty"`
}

type guardFailure struct {
	Step string        `json:"step"` // fields, picture or ids
	Diff []guardChange `json:"diff"`
}

func (s *Server) applyFailed(w http.ResponseWriter, e *apiError, wrote artworkWrote) {
	msg := e.Msg
	if msg == "" {
		slog.Error("internal error", "err", e.Err)
		msg = "internal error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.Code)
	json.NewEncoder(w).Encode(applyFailure{Error: msg, Wrote: wrote})
}

// handleArtworkApply applies one candidate to one file. See the file
// comment for the order; every gate a hand edit or PUT .../artwork passes
// runs before anything is downloaded or written.
func (s *Server) handleArtworkApply(w http.ResponseWriter, r *http.Request) {
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	t, e := s.writeAccess(r.Context(), caller(r), f)
	if e != nil {
		s.fail(w, e)
		return
	}
	var req artworkApplyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	client, fill, ok := s.artworkLookup(w, r, req.Fill)
	if !ok {
		return
	}
	if e := coverKind(t); e != nil {
		s.fail(w, e)
		return
	}
	ref, err := s.openRef(req.Ref, f.ID, time.Now())
	if err != nil {
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	for _, name := range req.Replace {
		if !slices.Contains(artworkTagFields, name) {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("replace: %q is not a field a lookup replaces (one of %s)", name, strings.Join(artworkTagFields, ", ")))
			return
		}
		if !slices.Contains(fill, name) {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("replace: %q is not being filled", name))
			return
		}
	}
	// Mount, trash, offline and the two-picture refusal, before anything is
	// fetched: a file that would refuse the picture is left entirely alone.
	if e := s.coverWritable(t); e != nil {
		s.fail(w, e)
		return
	}

	pic, err := s.fetchPicture(r.Context(), client, ref.ImageURL)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if errors.Is(err, artlookup.ErrBadPicture) {
			jsonError(w, http.StatusUnprocessableEntity, "the candidate's picture was refused, nothing was changed: "+err.Error())
			return
		}
		lookupFailed(w, err)
		return
	}

	// From here the file is being changed: a caller that hangs up must not
	// stop it between two writes.
	ctx := context.WithoutCancel(r.Context())
	res, wrote, fe := s.applyCandidate(ctx, t, ref, pic, fill, req.Replace, s.protection(r))
	if fe != nil {
		if fe.guard != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(applyFailure{Error: fe.err.Msg, Wrote: wrote, Guard: fe.guard})
			return
		}
		s.applyFailed(w, fe.err, wrote)
		return
	}
	s.recordOneFileApply(ctx, f.ID, ref)
	writeJSON(w, res)
}

type applyError struct {
	err   *apiError
	guard *guardFailure
}

// applyCandidate is apply's write sequence, for one file whose gates have
// passed and whose picture is in hand: fields, picture, id, each guarded.
// Stage 5's job calls it per file.
func (s *Server) applyCandidate(ctx context.Context, t *writeTarget, ref candidateRef, pic artlookup.Picture,
	fill, replace []string, protect tagwrite.Protection) (artworkApplyResult, artworkWrote, *applyError) {
	wrote := artworkWrote{Fields: []string{}, IDs: []string{}}
	f := t.f

	// An MP3 tagged only in ID3v1 gets its ID3v2 tag before the baseline is
	// read (tagwrite/id3.go), so the guard does not see the carry as a change.
	carry, err := tagwrite.NeedsID3v1Carry(t.abs)
	if err != nil {
		return artworkApplyResult{}, wrote, &applyError{err: internalErr(err)}
	}
	if carry {
		if err := s.timeTagWrite(f.Library, func() (tagwrite.Route, error) {
			return tagwrite.CarryID3v1(t.abs)
		}); err != nil {
			s.report(ctx, telemetry.Signal{
				Event: writeEvent(err), Library: f.Library, FileID: f.ID,
				Path: f.Path, Detail: "artwork lookup: copying the ID3v1 tag", Err: err,
			})
			return artworkApplyResult{}, wrote, &applyError{err: refuse(http.StatusUnprocessableEntity, err.Error())}
		}
	}

	// Re-read the file first, so the guard compares the file with itself and
	// not with a record a change on disk has left behind.
	if _, _, err := scan.RefreshFile(ctx, s.store, *t.lib, f.ID); err != nil {
		return artworkApplyResult{}, wrote, &applyError{err: internalErr(fmt.Errorf("re-reading before artwork apply: %w", err))}
	}
	fresh, err := s.recordByID(ctx, f.ID)
	if err != nil {
		return artworkApplyResult{}, wrote, &applyError{err: internalErr(err)}
	}
	t.f = fresh
	cur, err := s.artworkCurrent(ctx, fresh)
	if err != nil {
		return artworkApplyResult{}, wrote, &applyError{err: internalErr(err)}
	}
	before, err := s.snapRecord(ctx, f.ID)
	if err != nil {
		return artworkApplyResult{}, wrote, &applyError{err: internalErr(err)}
	}

	// guarded re-reads the record after a write and compares it with the
	// one before: only expect's fields may differ, and they must hold the
	// values written.
	guarded := func(step string, expect map[string]string) *applyError {
		if s.artworkWriteHook != nil {
			s.artworkWriteHook(step, t)
		}
		after, err := s.snapRecord(ctx, f.ID)
		if err != nil {
			return &applyError{err: internalErr(err)}
		}
		if diff := guardDiff(before, after, expect); len(diff) > 0 {
			msg := fmt.Sprintf("stopped after writing the %s: the file's record changed in a way the write did not ask for", step)
			s.report(ctx, telemetry.Signal{
				Event: telemetry.EventWriteFailed, Library: f.Library, FileID: f.ID, Path: f.Path,
				Detail: "artwork lookup: record guard after the " + step,
				Err:    fmt.Errorf("%s: %v", msg, diff),
			})
			return &applyError{err: refuse(http.StatusInternalServerError, msg), guard: &guardFailure{Step: step, Diff: diff}}
		}
		before = after
		return nil
	}

	// 1. Fields: only those ticked, only over a missing or placeholder value
	// unless replace names them.
	var patch tagPatch
	expect := map[string]string{}
	var kept []string
	for _, ch := range changes(cur, ref, fill, false) {
		if !ch.Fills && !slices.Contains(replace, ch.Field) {
			kept = append(kept, ch.Field)
			continue
		}
		v := ch.Value
		switch ch.Field {
		case "album":
			patch.Album = &v
		case "genre":
			patch.Genre = &v
		case "date":
			patch.Date = &v
		}
		expect[ch.Field] = v
		wrote.Fields = append(wrote.Fields, ch.Field)
	}
	if len(expect) > 0 {
		if e := s.writeTagPatch(ctx, t, patch, protect, "artwork lookup: writing fields"); e != nil {
			wrote.Fields = []string{}
			return artworkApplyResult{}, wrote, &applyError{err: e}
		}
		if e := guarded("fields", expect); e != nil {
			return artworkApplyResult{}, wrote, e
		}
	}

	// 2. The picture: nothing guarded may change but has_cover, to true.
	if e := s.embedCover(ctx, t, coverPicture{data: pic.Data, format: strings.TrimPrefix(pic.ContentType, "image/"),
		width: pic.Width, height: pic.Height}); e != nil {
		return artworkApplyResult{}, wrote, &applyError{err: e}
	}
	wrote.Picture = true
	if e := guarded("picture", map[string]string{"audio.has_cover": "true"}); e != nil {
		return artworkApplyResult{}, wrote, e
	}

	// 3. The candidate's own source's id (each candidate carries only its
	// own), when ids are filled and the format holds them.
	if slices.Contains(fill, "ids") && catalogid.Supported(f.Path) {
		for _, ch := range changes(cur, ref, []string{"ids"}, true) {
			v := ch.Value
			var p tagPatch
			if ch.Field == catalogid.FieldMusicBrainzReleaseGroup {
				p.MusicBrainzReleaseGroupID = &v
			} else {
				p.ITunesCollectionID = &v
			}
			if e := s.writeTagPatch(ctx, t, p, protect, "artwork lookup: writing the catalog id"); e != nil {
				return artworkApplyResult{}, wrote, &applyError{err: e}
			}
			wrote.IDs = append(wrote.IDs, ch.Field)
			if e := guarded("ids", map[string]string{"audio." + ch.Field: v}); e != nil {
				return artworkApplyResult{}, wrote, e
			}
		}
	}

	final, err := s.recordByID(ctx, f.ID)
	if err != nil {
		return artworkApplyResult{}, wrote, &applyError{err: internalErr(err)}
	}
	if kept == nil {
		kept = []string{}
	}
	return artworkApplyResult{File: *final, Wrote: wrote, Kept: kept}, wrote, nil
}

func (s *Server) recordByID(ctx context.Context, id string) (*search.Result, error) {
	results, _, err := search.Run(ctx, s.store, search.Query{ID: id})
	if err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("file %s is no longer indexed", id)
	}
	return &results[0], nil
}

// --- the record guard -------------------------------------------------------

// guardFields are the record fields an artwork apply must not change except
// where it means to (TC-0228 stage 3's list). comment is here and is never
// in a write set: long user comments are common and a lookup has no reason
// to touch one. Dotted names are inside the audio subdocument.
var guardFields = []string{
	"title", "artist", "album", "album_artist", "genre", "comment", "date",
	"catalog_number", "rating", "keywords",
	"audio.track", "audio.has_cover",
	"audio." + catalogid.FieldMusicBrainzReleaseGroup, "audio." + catalogid.FieldITunesCollection,
}

// recordSnap is the guarded fields of a record, each rendered as a string
// ("" when absent; JSON for a number, bool or list).
type recordSnap map[string]string

func (s *Server) snapRecord(ctx context.Context, id string) (recordSnap, error) {
	raw, err := s.store.GetFileDoc(ctx, id)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	out := recordSnap{}
	for _, k := range guardFields {
		var v any = doc
		for _, part := range strings.Split(k, ".") {
			m, _ := v.(map[string]any)
			v = m[part]
		}
		out[k] = guardValue(v)
	}
	return out, nil
}

func guardValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

// guardChange is one guarded field that differs from what it should be.
type guardChange struct {
	Field  string `json:"field"`
	Before string `json:"before"`
	After  string `json:"after"`
	// Expected is set for a field the write meant to change: it should
	// now hold this value.
	Expected *string `json:"expected,omitempty"`
}

func (g guardChange) String() string {
	if g.Expected != nil {
		return fmt.Sprintf("%s: %q, want %q", g.Field, g.After, *g.Expected)
	}
	return fmt.Sprintf("%s: %q -> %q", g.Field, g.Before, g.After)
}

// guardDiff compares two snapshots: a field in expect must now hold that
// value, every other field must be unchanged.
func guardDiff(before, after recordSnap, expect map[string]string) []guardChange {
	var out []guardChange
	for _, k := range guardFields {
		if want, ok := expect[k]; ok {
			if after[k] != want {
				out = append(out, guardChange{Field: k, Before: before[k], After: after[k], Expected: &want})
			}
			continue
		}
		if after[k] != before[k] {
			out = append(out, guardChange{Field: k, Before: before[k], After: after[k]})
		}
	}
	return out
}
