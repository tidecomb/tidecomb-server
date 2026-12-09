package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
	"github.com/tidecomb/tidecomb-server/internal/db"
)

// Custom search (TC-0228): the user's own artist and album or title in place
// of the file's tags, against one named catalog. The typed text is used for
// the request only and is never written to a file, and nothing found this way
// is applied without a choice.
//
//	GET  /api/files/{id}/artwork/candidates?artist=&album=|title=&source=
//	POST /api/artwork/results/search  {row, artist, album|title, source}

// maxSearchText bounds each typed value: it goes to a third party.
const maxSearchText = 200

// maxRowCandidates bounds a results row that custom searches add to.
const maxRowCandidates = 40

type artworkSearchTerms struct {
	Source string `json:"source"` // itunes (default) or musicbrainz
	Artist string `json:"artist"`
	// Exactly one of Album and Title says what is searched for.
	Album string `json:"album"`
	Title string `json:"title"`
}

func (t *artworkSearchTerms) check() *apiError {
	t.Artist, t.Album, t.Title = strings.TrimSpace(t.Artist), strings.TrimSpace(t.Album), strings.TrimSpace(t.Title)
	if t.Source == "" {
		t.Source = artlookup.SourceITunes
	}
	switch {
	case t.Source != artlookup.SourceITunes && t.Source != artlookup.SourceMusicBrainz:
		return refuse(http.StatusBadRequest, "source must be itunes or musicbrainz")
	case t.Artist == "":
		return refuse(http.StatusBadRequest, "artist is required")
	case (t.Album == "") == (t.Title == ""):
		return refuse(http.StatusBadRequest, "give either album or title")
	case t.Title != "" && !artlookup.HasSongSearch(t.Source):
		return refuse(http.StatusBadRequest, "MusicBrainz can only be searched by album")
	}
	for _, v := range []string{t.Artist, t.Album, t.Title} {
		if utf8.RuneCountInString(v) > maxSearchText {
			return refuse(http.StatusBadRequest, fmt.Sprintf("search text is limited to %d characters", maxSearchText))
		}
	}
	return nil
}

// addCandidates appends the candidates the row does not have, after the ones
// it does: apply refers to a candidate by its index, so none may move. The
// same release is one candidate; the same album name from another catalog is
// another, since its picture may be the one wanted.
func addCandidates(have, found []artlookup.Candidate) ([]artlookup.Candidate, int) {
	added := 0
	for _, c := range found {
		if len(have) >= maxRowCandidates {
			break
		}
		if slices.ContainsFunc(have, func(h artlookup.Candidate) bool {
			return h.Source == c.Source && h.ID == c.ID
		}) {
			continue
		}
		have = append(have, c)
		added++
	}
	return have, added
}

type artworkRowSearchRequest struct {
	Row int64 `json:"row"`
	artworkSearchTerms
}

type artworkRowSearchResult struct {
	Row    artworkResultView `json:"row"`
	Added  int               `json:"added"`
	Errors []string          `json:"errors,omitempty"`
}

// handleArtworkResultsSearch searches for one results row and adds what is
// new to it. A row that had been skipped or had found nothing waits for a
// decision again. Gate order: body (400), a row the caller can write (404),
// the switch (409).
func (s *Server) handleArtworkResultsSearch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req artworkRowSearchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if e := req.check(); e != nil {
		s.fail(w, e)
		return
	}
	rows, err := s.writableRows(ctx, caller(r), []int64{req.Row})
	if err != nil {
		s.internalError(w, err)
		return
	}
	gone := fmt.Sprintf("result %d not found (cleared, expired, or not yours to change)", req.Row)
	if len(rows) == 0 {
		jsonError(w, http.StatusNotFound, gone)
		return
	}
	client, _, ok := s.artworkLookup(w, r, nil)
	if !ok {
		return
	}
	res, err := s.newArtLookup(client).Manual(ctx, req.Source, req.Artist, req.Album, req.Title)
	if err != nil {
		if ctx.Err() != nil {
			return // the caller left; nothing to answer
		}
		lookupFailed(w, err)
		return
	}
	added := 0
	err = s.store.UpdateArtworkCandidates(ctx, req.Row, func(candidates, state string) (string, string) {
		all, n := addCandidates(rowCandidates(db.ArtworkLookup{Candidates: candidates}), res.Candidates)
		added = n
		if n > 0 && (state == db.ArtworkStateNothing || state == db.ArtworkStateSkipped) {
			state = db.ArtworkStateReview
		}
		b, _ := json.Marshal(all)
		return string(b), state
	})
	if errors.Is(err, db.ErrNoArtworkLookup) {
		jsonError(w, http.StatusNotFound, gone)
		return
	}
	if err != nil {
		s.internalError(w, err)
		return
	}
	rows, err = s.store.GetArtworkLookups(ctx, []int64{req.Row}, time.Now().Unix())
	if err != nil {
		s.internalError(w, err)
		return
	}
	if len(rows) == 0 {
		jsonError(w, http.StatusNotFound, gone)
		return
	}
	views, err := s.resultViews(ctx, rows)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, artworkRowSearchResult{Row: views[0], Added: added, Errors: res.Errors})
}
