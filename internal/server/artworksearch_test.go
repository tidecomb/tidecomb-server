package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
	"github.com/tidecomb/tidecomb-server/internal/db"
)

// TestArtworkCustomSearchRow: a custom search adds what is new after the
// row's candidates, so no index moves, and puts a row that found nothing back
// up for a decision.
func TestArtworkCustomSearchRow(t *testing.T) {
	requireKid3(t)
	e := newRunEnv(t)
	e.enable("")
	id, _ := e.add("a.mp3", singleTags())
	old := artlookup.Candidate{Source: artlookup.SourceITunes, ID: "1", Album: "Same Name", ImageURL: "https://x/1"}
	same := old
	same.Album = "Listed Again" // the same release by id
	other := artlookup.Candidate{Source: artlookup.SourceITunes, ID: "2", Album: "Same Name", ImageURL: "https://x/2"}
	e.src.answers["Typed Title"] = fakeAnswer{cands: []artlookup.Candidate{same, other}}

	put := func(state string, cands []artlookup.Candidate) int64 {
		t.Helper()
		b, _ := json.Marshal(cands)
		row, err := e.store.PutArtworkLookup(t.Context(), db.ArtworkLookup{Library: "music", GroupKey: "g",
			State: state, Applied: -1, Candidates: string(b), LookedUpAt: 1, ExpiresAt: 1 << 40, FileIDs: []string{id}})
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	search := func(row int64) artworkRowSearchResult {
		t.Helper()
		w := jsonRequest(t, e.h, "POST", "/api/artwork/results/search",
			fmt.Sprintf(`{"row":%d,"artist":"Typed Artist","title":"Typed Title"}`, row), "secret")
		if w.Code != http.StatusOK {
			t.Fatalf("search: %d %s", w.Code, w.Body)
		}
		var got artworkRowSearchResult
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	got := search(put(db.ArtworkStateReview, []artlookup.Candidate{old}))
	if got.Added != 1 || len(got.Row.Candidates) != 2 || got.Row.Candidates[0].ID != "1" || got.Row.Candidates[1].ID != "2" {
		t.Fatalf("added %d, candidates %+v", got.Added, got.Row.Candidates)
	}
	if again := search(got.Row.ID); again.Added != 0 || len(again.Row.Candidates) != 2 {
		t.Errorf("a repeat added %d", again.Added)
	}
	if got := search(put(db.ArtworkStateNothing, nil)); got.Row.State != db.ArtworkStateReview || got.Added != 2 {
		t.Errorf("nothing row: state %s, added %d", got.Row.State, got.Added)
	}

	for body, want := range map[string]int{
		`{"row":999999,"artist":"a","title":"t"}`:                             http.StatusNotFound,
		`{"row":1,"artist":"","title":"t"}`:                                   http.StatusBadRequest,
		`{"row":1,"artist":"a"}`:                                              http.StatusBadRequest,
		`{"row":1,"artist":"a","title":"t","source":"musicbrainz"}`:           http.StatusBadRequest,
		`{"row":1,"artist":"a","title":"t","album":"b","source":"elsewhere"}`: http.StatusBadRequest,
	} {
		if w := jsonRequest(t, e.h, "POST", "/api/artwork/results/search", body, "secret"); w.Code != want {
			t.Errorf("%s: %d, want %d (%s)", body, w.Code, want, w.Body)
		}
	}

	// One file: only what the typed text found, and no row is made or changed.
	w := jsonRequest(t, e.h, "GET", "/api/files/"+id+"/artwork/candidates?artist=Typed+Artist&title=Typed+Title", "", "secret")
	var one artworkCandidatesView
	if err := json.Unmarshal(w.Body.Bytes(), &one); err != nil || w.Code != http.StatusOK {
		t.Fatalf("one file: %d %s", w.Code, w.Body)
	}
	if len(one.Candidates) == 0 || one.Candidates[0].Ref == "" || one.Result != nil {
		t.Errorf("one file: %s", w.Body)
	}
}

// TestArtworkFailedLookupLeavesARow: a lookup the catalogs could not answer is
// listed with why, so it can be searched by hand, and the next run asks again.
func TestArtworkFailedLookupLeavesARow(t *testing.T) {
	requireKid3(t)
	e := newRunEnv(t)
	e.enable("")
	id, _ := e.add("a.mp3", singleTags())
	e.src.answers["Test Song"] = fakeAnswer{err: errors.New("boom")}
	body := `{"selector":` + idsSelector(id) + `,"accept":"exact"}`

	for run := 1; run <= 2; run++ {
		e.start(body)
		e.wait()
		page := e.results("?state=nothing")
		if page.Total != 1 || !strings.Contains(page.Rows[0].Error, "iTunes could not answer") {
			t.Fatalf("run %d: %+v", run, page)
		}
		if len(e.src.asked) != run {
			t.Fatalf("run %d: asked %d times", run, len(e.src.asked))
		}
	}

	e.src.answers["Typed Title"] = fakeAnswer{cands: []artlookup.Candidate{{Source: artlookup.SourceITunes, ID: "7", ImageURL: "https://x/7"}}}
	w := jsonRequest(t, e.h, "POST", "/api/artwork/results/search",
		fmt.Sprintf(`{"row":%d,"artist":"a","title":"Typed Title"}`, e.results("?state=nothing").Rows[0].ID), "secret")
	var got artworkRowSearchResult
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Row.State != db.ArtworkStateReview || got.Row.Error != "" {
		t.Fatalf("after a search: %d %s", w.Code, w.Body)
	}
}
