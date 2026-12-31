package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// TC-0228 stage 5: lookups over many files, and the results. The catalogs
// are a fake Source and a fake picture download (Server.artworkSources,
// artworkPicture), so nothing touches the network and nothing waits on the
// process-wide limiters; the writes are real kid3 writes on synthetic files.

// fakeSource answers by the text looked up: the album for an album group,
// the title for a single.
type fakeSource struct {
	mu      sync.Mutex
	asked   []string
	answers map[string]fakeAnswer
	// before runs before each answer (a test turning the switch off).
	before func(n int)
}

type fakeAnswer struct {
	cands []artlookup.Candidate
	err   error
}

func (f *fakeSource) Name() string { return artlookup.SourceITunes }

func (f *fakeSource) answer(key string) ([]artlookup.Candidate, error) {
	f.mu.Lock()
	f.asked = append(f.asked, key)
	n := len(f.asked)
	a := f.answers[key]
	before := f.before
	f.mu.Unlock()
	if before != nil {
		before(n)
	}
	return a.cands, a.err
}

func (f *fakeSource) Album(_ context.Context, _, album string) ([]artlookup.Candidate, error) {
	return f.answer(album)
}

func (f *fakeSource) Song(_ context.Context, _, title string) ([]artlookup.Candidate, error) {
	return f.answer(title)
}

func (f *fakeSource) ByID(context.Context, string) (*artlookup.Candidate, error) { return nil, nil }

func (f *fakeSource) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.asked)
}

// fakeCand is a candidate whose catalog id (digits, like iTunes') follows
// the album, so two albums are two releases to rank.
func fakeCand(album string, score float64) artlookup.Candidate {
	sum := 0
	for _, c := range album {
		sum += int(c)
	}
	return artlookup.Candidate{Source: artlookup.SourceITunes, Artist: "Band", Album: album, Score: score,
		ThumbURL: fakeArtURL, ImageURL: fakeArtURL, ID: fmt.Sprintf("14408%05d", sum), Kind: artlookup.KindAlbum,
		WriteAlbum: album, Genre: "Pop", Year: "2014"}
}

type runEnv struct {
	*lookupEnv
	src      *fakeSource
	pictures int
	pmu      sync.Mutex
}

func newRunEnv(t *testing.T) *runEnv {
	e := &runEnv{lookupEnv: newLookupEnv(t), src: &fakeSource{answers: map[string]fakeAnswer{}}}
	e.s.artworkSources = func() []artlookup.Source { return []artlookup.Source{e.src} }
	e.s.artworkPicture = func(ctx context.Context, url string) (artlookup.Picture, error) {
		e.pmu.Lock()
		e.pictures++
		e.pmu.Unlock()
		return artlookup.CheckPicture(e.cat.picture)
	}
	return e
}

func albumTags(title string) map[string]string {
	return map[string]string{"title": title, "artist": "Band", "album": "Real Album", "comment": threeLineComment}
}

func singleOf(title string) map[string]string {
	return map[string]string{"title": title, "artist": "Solo", "album": "Unknown Album"}
}

func idsSelector(ids ...string) string {
	b, _ := json.Marshal(ids)
	return `{"ids":` + string(b) + `}`
}

func (e *runEnv) start(body string) *artworkJob {
	e.t.Helper()
	w := jsonRequest(e.t, e.h, "POST", "/api/artwork/lookups", body, "secret")
	if w.Code != http.StatusAccepted {
		e.t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	return e.wait()
}

// wait polls until the run is idle and returns it.
func (e *runEnv) wait() *artworkJob {
	e.t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		w := jsonRequest(e.t, e.h, "GET", "/api/artwork/lookups", "", "secret")
		var j artworkJob
		if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil {
			e.t.Fatal(err)
		}
		if j.State == transBatchStateIdle {
			return &j
		}
		time.Sleep(50 * time.Millisecond)
	}
	e.t.Fatal("run did not finish")
	return nil
}

func (e *runEnv) results(query string) artworkResultsPage {
	e.t.Helper()
	w := jsonRequest(e.t, e.h, "GET", "/api/artwork/results"+query, "", "secret")
	if w.Code != http.StatusOK {
		e.t.Fatalf("results: %d %s", w.Code, w.Body)
	}
	var p artworkResultsPage
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *runEnv) count() int {
	e.t.Helper()
	w := jsonRequest(e.t, e.h, "GET", "/api/artwork/results/count", "", "secret")
	var c map[string]int
	if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil {
		e.t.Fatal(err)
	}
	return c["review"]
}

// history returns the artwork history row and its saved output. A run reads
// as idle before its row is written, so this polls for the row.
func (e *runEnv) history() (db.JobHistory, string) {
	e.t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(10 * time.Second)
	for {
		rows, err := e.store.ListJobHistory(ctx, 0, 20)
		if err != nil {
			e.t.Fatal(err)
		}
		for _, h := range rows {
			if h.Kind == "artwork" {
				out, err := e.store.JobHistoryLog(ctx, h.ID)
				if err != nil {
					e.t.Fatal(err)
				}
				return h, out
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatal("no artwork history row")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (e *runEnv) hasCover(id string) bool {
	return e.record(id)["audio.has_cover"] == "true"
}

func TestArtworkRunAppliesGroupsAndRecordsResults(t *testing.T) {
	e := newRunEnv(t)
	e.enable("")
	a1, _ := e.add("a1.mp3", albumTags("One"))
	a2, _ := e.add("a2.mp3", albumTags("Two"))
	low, _ := e.add("s1.mp3", singleOf("Low Song"))
	none, _ := e.add("s2.mp3", singleOf("Missing Song"))
	e.src.answers["Real Album"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("Real Album", 1.0)}}
	e.src.answers["Low Song"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("Other Album", 0.6)}}

	// The summary sends nothing and says what a run would do.
	sel := idsSelector(a1, a2, low, none)
	w := jsonRequest(t, e.h, "POST", "/api/artwork/lookups/summary", `{"selector":`+sel+`}`, "secret")
	var sum artworkLookupSummary
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil || w.Code != http.StatusOK {
		t.Fatalf("summary: %d %s", w.Code, w.Body)
	}
	if sum.Files != 4 || sum.Groups != 3 || sum.Singles != 2 || sum.EstimateSeconds != 3*lookupSecondsPerGroup || e.src.count() != 0 {
		t.Fatalf("summary = %+v, asked %d", sum, e.src.count())
	}

	j := e.start(`{"selector":` + sel + `,"accept":"exact"}`)
	r := j.Result
	if j.Error != "" || r.Groups != 3 || r.Applied != 1 || r.AppliedFiles != 2 || r.Review != 1 || r.Nothing != 1 || r.LookedUp != 4 {
		t.Fatalf("run = %+v / %+v", j, r)
	}
	if e.src.count() != 3 {
		t.Errorf("asked %d times, want once per group (3)", e.src.count())
	}
	if e.pictures != 1 {
		t.Errorf("picture fetched %d times, want once for the album group", e.pictures)
	}
	if !e.hasCover(a1) || !e.hasCover(a2) || e.hasCover(low) || e.hasCover(none) {
		t.Fatal("covers not where expected")
	}
	if got := e.record(a1); got["comment"] != threeLineComment || got["title"] != "One" || got["album"] != "Real Album" || got["genre"] != "Pop" {
		t.Errorf("a1 after apply: %v", got)
	}

	// Rows: one per group, each file in one row; the count is the review row.
	all := e.results("?run=" + r.Run)
	if all.Total != 3 {
		t.Fatalf("rows = %d, want 3", all.Total)
	}
	states := map[string]artworkResultView{}
	for _, row := range all.Rows {
		states[row.State] = row
	}
	if ap := states[db.ArtworkStateApplied]; len(ap.Files) != 2 || ap.Applied != 0 || ap.Single {
		t.Errorf("applied row = %+v", ap)
	}
	if rv := states[db.ArtworkStateReview]; len(rv.Files) != 1 || rv.Files[0].ID != low || !rv.Single || rv.Candidates[0].Tier != artlookup.TierBest {
		t.Errorf("review row = %+v", rv)
	}
	if nr := states[db.ArtworkStateNothing]; len(nr.Files) != 1 || nr.Files[0].ID != none {
		t.Errorf("nothing row = %+v", nr)
	}
	if n := e.count(); n != 1 {
		t.Errorf("count = %d, want 1", n)
	}
	if n := len(e.results("?state=review&library=music").Rows); n != 1 {
		t.Errorf("review rows in music = %d", n)
	}
	if n := len(e.results("?library=nope").Rows); n != 0 {
		t.Errorf("rows in an unknown library = %d", n)
	}

	// History: completed, the summary, and the files not applied by id.
	h, out := e.history()
	if h.State != db.JobStateCompleted || h.JobID != "artwork:global" || !strings.Contains(h.Summary, `"applied_files":2`) {
		t.Errorf("history = %+v", h)
	}
	if !strings.Contains(out, low+"\tto review") || !strings.Contains(out, none+"\tnothing found") || strings.Contains(out, a1) {
		t.Errorf("saved output = %q", out)
	}

	// Files with a row are left out; with nothing left, the run is refused.
	w = jsonRequest(t, e.h, "POST", "/api/artwork/lookups", `{"selector":`+sel+`}`, "secret")
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "already looked up") {
		t.Fatalf("second run: %d %s", w.Code, w.Body)
	}
	// "again" looks the art-less ones up again, replacing their rows.
	before := e.src.count()
	j = e.start(`{"selector":` + sel + `,"again":true}`)
	if j.Result.HasArtwork != 2 || j.Result.Groups != 2 || e.src.count() != before+2 {
		t.Fatalf("again: %+v, asked %d", j.Result, e.src.count()-before)
	}
	if all := e.results(""); all.Total != 3 {
		t.Errorf("rows after again = %d, want 3 (each file in one row)", all.Total)
	}
}

func TestArtworkRunStopsOnRateLimit(t *testing.T) {
	e := newRunEnv(t)
	e.enable("")
	s1, _ := e.add("s1.mp3", singleOf("First"))
	s2, _ := e.add("s2.mp3", singleOf("Second"))
	s3, _ := e.add("s3.mp3", singleOf("Third"))
	e.src.answers["First"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("First Album", 0.95)}}
	e.src.answers["Second"] = fakeAnswer{err: &artlookup.RateLimitError{Host: "itunes.apple.com"}}

	j := e.start(`{"selector":` + idsSelector(s1, s2, s3) + `}`)
	r := j.Result
	if j.Error != "" || r.Stopped != artworkStopRateLimit || r.RateLimited != "itunes.apple.com" || r.Applied != 1 || r.NotReached != 2 {
		t.Fatalf("run = %+v / %+v", j, r)
	}
	want := "Stopped: iTunes is refusing requests (rate limit). 1 of 3 looked up; run again later on the rest."
	if r.Message != want {
		t.Errorf("message = %q, want %q", r.Message, want)
	}
	if e.src.count() != 2 {
		t.Errorf("asked %d, want 2 (nothing after the refusal)", e.src.count())
	}
	if !e.hasCover(s1) || e.hasCover(s2) {
		t.Error("the applied file must stay applied, the rest untouched")
	}
	// A stop is not a failure; only the first group has a row.
	if h, _ := e.history(); h.State != db.JobStateCompleted || h.Error != "" {
		t.Errorf("history = %+v", h)
	}
	if n := e.results("").Total; n != 1 {
		t.Errorf("rows = %d, want 1", n)
	}
}

func TestArtworkRunGuardTripStopsRun(t *testing.T) {
	e := newRunEnv(t)
	e.enable("")
	a1, _ := e.add("a1.mp3", albumTags("One"))
	a2, _ := e.add("a2.mp3", albumTags("Two"))
	s1, _ := e.add("s1.mp3", singleOf("Later"))
	e.src.answers["Real Album"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("Real Album", 1.0)}}
	e.src.answers["Later"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("Later Album", 1.0)}}
	// Album "Real Album" is already present, so the first write is the
	// genre/date; the hook changes the title behind it.
	tripped := false
	e.s.artworkWriteHook = func(step string, wt *writeTarget) {
		if step != "fields" || tripped {
			return
		}
		tripped = true
		if err := tagwrite.Write(wt.abs, tagwrite.Fields{Title: ptr("rewritten")}); err != nil {
			t.Error(err)
		}
		if _, _, err := scan.RefreshFile(context.Background(), e.store, *e.lib, wt.f.ID); err != nil {
			t.Error(err)
		}
	}
	j := e.start(`{"selector":` + idsSelector(a1, a2, s1) + `}`)
	r := j.Result
	if j.Error == "" || r.Guard == nil || r.Guard.Step != "fields" || len(r.Guard.Diff) == 0 || r.Guard.Diff[0].Field != "title" {
		t.Fatalf("run = %+v / %+v", j, r)
	}
	if e.hasCover(a1) || e.hasCover(a2) || e.hasCover(s1) {
		t.Error("nothing after the trip may be written")
	}
	if e.src.count() != 1 {
		t.Errorf("asked %d, want 1 (the run stopped)", e.src.count())
	}
	h, out := e.history()
	if h.State != db.JobStateFailed || !strings.Contains(h.Summary, `"guard"`) {
		t.Errorf("history = %+v", h)
	}
	if !strings.Contains(out, s1+"\tnot reached") {
		t.Errorf("saved output = %q", out)
	}
}

func TestArtworkRunStopsWhenSwitchedOff(t *testing.T) {
	e := newRunEnv(t)
	e.enable("")
	s1, _ := e.add("s1.mp3", singleOf("First"))
	s2, _ := e.add("s2.mp3", singleOf("Second"))
	e.src.answers["First"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("First Album", 0.6)}}
	e.src.answers["Second"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("Second Album", 0.6)}}
	// The admin turns lookups off while the first group is being asked.
	e.src.before = func(n int) {
		if n == 1 {
			if err := e.store.SetArtworkLookupEnabled(context.Background(), false); err != nil {
				t.Error(err)
			}
		}
	}
	j := e.start(`{"selector":` + idsSelector(s1, s2) + `,"accept":"ask"}`)
	r := j.Result
	if r.Stopped != artworkStopTurnedOff || r.Review != 1 || r.NotReached != 1 || !strings.Contains(r.Message, "turned off") {
		t.Fatalf("run = %+v", r)
	}
	if e.src.count() != 1 {
		t.Errorf("asked %d, want 1: the switch is re-read before each group", e.src.count())
	}
}

func TestArtworkResultsApplySkipClear(t *testing.T) {
	e := newRunEnv(t)
	e.enable("")
	s1, _ := e.add("s1.mp3", singleOf("First"))
	s2, _ := e.add("s2.mp3", singleOf("Second"))
	e.src.answers["First"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("Best", 0.6), fakeCand("Next", 0.55)}}
	e.src.answers["Second"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("Other", 0.6)}}
	e.start(`{"selector":` + idsSelector(s1, s2) + `,"accept":"ask"}`)
	if n := e.count(); n != 2 {
		t.Fatalf("count = %d, want 2", n)
	}
	rows := e.results("?state=review").Rows
	byFile := map[string]int64{}
	for _, r := range rows {
		byFile[r.Files[0].ID] = r.ID
	}

	// The one-file dialog answers from the row, asking nothing.
	asked := e.src.count()
	w := jsonRequest(t, e.h, "GET", "/api/files/"+s1+"/artwork/candidates", "", "secret")
	var cv artworkCandidatesView
	if err := json.Unmarshal(w.Body.Bytes(), &cv); err != nil || w.Code != http.StatusOK {
		t.Fatalf("candidates: %d %s", w.Code, w.Body)
	}
	if cv.Result == nil || cv.Result.ID != byFile[s1] || len(cv.Candidates) != 2 || e.src.count() != asked {
		t.Fatalf("candidates from the row: %+v, asked %d", cv, e.src.count()-asked)
	}

	// Apply chosen: the second candidate of s1's row.
	body := fmt.Sprintf(`{"choices":[{"row":%d,"candidate":1}]}`, byFile[s1])
	if w := jsonRequest(t, e.h, "POST", "/api/artwork/results/apply", body, "secret"); w.Code != http.StatusAccepted {
		t.Fatalf("apply chosen: %d %s", w.Code, w.Body)
	}
	j := e.wait()
	if j.Mode != artworkModeApply || j.Result.AppliedFiles != 1 || j.Error != "" {
		t.Fatalf("apply run = %+v / %+v", j, j.Result)
	}
	if !e.hasCover(s1) || e.record(s1)["album"] != "Next" {
		t.Errorf("s1 after apply chosen: %v", e.record(s1))
	}
	if n := e.count(); n != 1 {
		t.Errorf("count after apply = %d, want 1", n)
	}
	ap := e.results("?state=applied").Rows
	if len(ap) != 1 || ap[0].Applied != 1 {
		t.Errorf("applied rows = %+v", ap)
	}
	// Refusals: a candidate that is not there, a row that is not there.
	if w := jsonRequest(t, e.h, "POST", "/api/artwork/results/apply", fmt.Sprintf(`{"choices":[{"row":%d,"candidate":5}]}`, byFile[s2]), "secret"); w.Code != http.StatusBadRequest {
		t.Errorf("bad candidate: %d", w.Code)
	}
	if w := jsonRequest(t, e.h, "POST", "/api/artwork/results/apply", `{"choices":[{"row":99999,"candidate":0}]}`, "secret"); w.Code != http.StatusNotFound {
		t.Errorf("missing row: %d", w.Code)
	}

	// Skip, then Clear by state.
	w = jsonRequest(t, e.h, "POST", "/api/artwork/results/skip", fmt.Sprintf(`{"ids":[%d]}`, byFile[s2]), "secret")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"skipped":1`) || e.count() != 0 {
		t.Fatalf("skip: %d %s, count %d", w.Code, w.Body, e.count())
	}
	w = jsonRequest(t, e.h, "DELETE", "/api/artwork/results?state=skipped", "", "secret")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"removed":1`) {
		t.Fatalf("clear: %d %s", w.Code, w.Body)
	}
	if n := e.results("").Total; n != 1 {
		t.Errorf("rows after clear = %d, want 1", n)
	}
	// A cleared file is looked up by the next run without "again".
	j = e.start(`{"selector":` + idsSelector(s2) + `,"accept":"ask"}`)
	if j.Result.Groups != 1 || j.Result.AlreadyLookedUp != 0 {
		t.Errorf("after clear: %+v", j.Result)
	}

	// Search again (fresh) replaces the file's row.
	old := e.results("?state=review").Rows[0].ID
	w = jsonRequest(t, e.h, "GET", "/api/files/"+s2+"/artwork/candidates?fresh=1", "", "secret")
	if err := json.Unmarshal(w.Body.Bytes(), &cv); err != nil || w.Code != http.StatusOK {
		t.Fatalf("fresh: %d %s", w.Code, w.Body)
	}
	if cv.Result == nil || cv.Result.ID == old {
		t.Errorf("fresh lookup did not replace the row: %+v", cv.Result)
	}
	if n := e.results("").Total; n != 2 {
		t.Errorf("rows after fresh = %d, want 2", n)
	}
}

// TestArtworkResultsApplyReplace: Apply chosen keeps a value the track has
// unless `replace` names the field (the Album art page's "Replace existing"
// ticks); a missing value is filled either way, and an unnamed field is kept.
func TestArtworkResultsApplyReplace(t *testing.T) {
	e := newRunEnv(t)
	e.enable("")
	id, _ := e.add("wrong.mp3", map[string]string{"title": "Song", "artist": "Band", "album": "Wrong Album", "genre": "Rock"})
	e.src.answers["Wrong Album"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("Right Album", 0.6)}}
	e.start(`{"selector":` + idsSelector(id) + `,"accept":"ask"}`)
	rows := e.results("?state=review").Rows
	if len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	apply := func(replace string) {
		t.Helper()
		body := fmt.Sprintf(`{"choices":[{"row":%d,"candidate":0}],"replace":%s}`, rows[0].ID, replace)
		if w := jsonRequest(t, e.h, "POST", "/api/artwork/results/apply", body, "secret"); w.Code != http.StatusAccepted {
			t.Fatalf("apply chosen %s: %d %s", replace, w.Code, w.Body)
		}
		if j := e.wait(); j.Error != "" || j.Result.AppliedFiles != 1 {
			t.Fatalf("apply run %s = %+v / %+v", replace, j, j.Result)
		}
	}

	apply(`[]`)
	if r := e.record(id); r["album"] != "Wrong Album" || r["genre"] != "Rock" || r["date"] != "2014" || !e.hasCover(id) {
		t.Fatalf("without replace: %v (want album and genre kept, year filled, a picture)", r)
	}
	apply(`["album"]`)
	if r := e.record(id); r["album"] != "Right Album" || r["genre"] != "Rock" {
		t.Fatalf("replace album: %v (want the album replaced, the genre kept)", r)
	}
}

func TestArtworkRunGates(t *testing.T) {
	e := newRunEnv(t)
	s1, _ := e.add("s1.mp3", singleOf("First"))
	body := `{"selector":` + idsSelector(s1) + `}`
	if w := jsonRequest(t, e.h, "POST", "/api/artwork/lookups", body, "secret"); w.Code != http.StatusConflict {
		t.Errorf("off: %d %s", w.Code, w.Body)
	}
	e.enable(`["album"]`)
	if w := jsonRequest(t, e.h, "POST", "/api/artwork/lookups", `{"selector":`+idsSelector(s1)+`,"fill":["genre"]}`, "secret"); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("fill outside the ceiling: %d", w.Code)
	}
	if w := jsonRequest(t, e.h, "POST", "/api/artwork/lookups", `{"selector":`+idsSelector(s1)+`,"accept":"sometimes"}`, "secret"); w.Code != http.StatusBadRequest {
		t.Errorf("bad tier: %d", w.Code)
	}
	if e.src.count() != 0 {
		t.Errorf("refusals asked the catalogs %d times", e.src.count())
	}
}

func TestArtworkResultsExpiryAndPrune(t *testing.T) {
	e := newRunEnv(t)
	ctx := context.Background()
	live, _ := e.add("a.mp3", singleOf("A"))
	old, _ := e.add("b.mp3", singleOf("B"))
	gone, _ := e.add("c.mp3", singleOf("C"))
	now := time.Now().Unix()
	put := func(file string, looked, expires int64) {
		if _, err := e.store.PutArtworkLookup(ctx, db.ArtworkLookup{Library: "music", GroupKey: file,
			State: db.ArtworkStateReview, Applied: -1, LookedUpAt: looked, ExpiresAt: expires, FileIDs: []string{file}}); err != nil {
			t.Fatal(err)
		}
	}
	put(live, now, now+86400)
	put(old, now-10*86400, now-3*86400)
	put(gone, now, now+86400)
	if _, err := e.store.DeleteFile(ctx, "music", gone); err != nil {
		t.Fatal(err)
	}
	// Expired and orphaned rows are hidden at once, before any prune.
	if n := e.count(); n != 1 {
		t.Errorf("count = %d, want 1", n)
	}
	if n, err := e.s.pruneArtworkLookups(ctx, time.Now()); err != nil || n != 2 {
		t.Errorf("prune removed %d (%v), want 2", n, err)
	}
	// Shortening the retention applies to rows already there.
	put(old, now-2*86400, now+86400)
	if n := e.count(); n != 2 {
		t.Fatalf("count = %d, want 2", n)
	}
	if w := jsonRequest(t, e.h, "PATCH", "/api/setup", `{"artwork_lookup":{"keep_days":1}}`, "secret"); w.Code != http.StatusOK {
		t.Fatalf("keep_days: %d %s", w.Code, w.Body)
	}
	if n := e.count(); n != 1 {
		t.Errorf("count after retention 1 day = %d, want 1", n)
	}
	// The scheduler knows the job.
	found := false
	for _, j := range e.s.maint.globalJobs() {
		found = found || j.name == db.JobArtworkPrune
	}
	if !found {
		t.Error("artwork_prune is not a global maintenance job")
	}
}

// A group only partly written: the file missed waits in a row of its own,
// and a later selection is told which rows hold its files.
func TestArtworkRunPartlyAppliedGroup(t *testing.T) {
	e := newRunEnv(t)
	e.enable("")
	a1, _ := e.add("a1.mp3", albumTags("One"))
	a2, a2path := e.add("a2.mp3", albumTags("Two"))
	e.src.answers["Real Album"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("Real Album", 1.0)}}
	// a2 stops being writable once the lookup has been answered.
	e.s.artworkPicture = func(context.Context, string) (artlookup.Picture, error) {
		if err := os.WriteFile(a2path, []byte("not audio"), 0o644); err != nil {
			t.Fatal(err)
		}
		return artlookup.CheckPicture(e.cat.picture)
	}
	j := e.start(`{"selector":` + idsSelector(a1, a2) + `}`)
	if j.Result.AppliedFiles != 1 || j.Result.Applied != 1 || j.Result.Review != 1 || j.Result.Refused != 1 {
		t.Fatalf("result = %+v", j.Result)
	}
	applied, review := e.results("?state=applied"), e.results("?state=review")
	if applied.Total != 1 || len(applied.Rows[0].Files) != 1 || applied.Rows[0].Files[0].ID != a1 {
		t.Fatalf("applied = %+v", applied.Rows)
	}
	if review.Total != 1 || len(review.Rows[0].Files) != 1 || review.Rows[0].Files[0].ID != a2 {
		t.Fatalf("review = %+v", review.Rows)
	}

	w := jsonRequest(t, e.h, "POST", "/api/artwork/lookups/summary", `{"selector":`+idsSelector(a2)+`}`, "secret")
	var sum artworkLookupSummary
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	id := review.Rows[0].ID
	if sum.AlreadyLookedUp != 1 || len(sum.LookedUpRows) != 1 || sum.LookedUpRows[0] != (artworkLookedUpRow{Row: id, State: "review", Files: 1}) {
		t.Fatalf("summary = %s", w.Body)
	}
	if p := e.results(fmt.Sprintf("?rows=%d", id)); p.Total != 1 || p.Rows[0].ID != id {
		t.Fatalf("rows filter = %+v", p)
	}
	if w := jsonRequest(t, e.h, "GET", "/api/artwork/results?rows=x", "", "secret"); w.Code != http.StatusBadRequest {
		t.Fatalf("bad rows = %d", w.Code)
	}
}

// Apply chosen keeps to what the lookup was asked to fill; a replace tick
// still writes its field.
func TestArtworkResultsApplyKeepsRunFill(t *testing.T) {
	e := newRunEnv(t)
	e.enable("")
	one, _ := e.add("s1.mp3", singleOf("One"))
	two, _ := e.add("s2.mp3", singleOf("Two"))
	e.src.answers["One"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("Found One", 1.0)}}
	e.src.answers["Two"] = fakeAnswer{cands: []artlookup.Candidate{fakeCand("Found Two", 1.0)}}
	e.start(`{"selector":` + idsSelector(one, two) + `,"accept":"ask","fill":["genre"]}`)

	row := map[string]artworkResultView{}
	for _, r := range e.results("?state=review").Rows {
		if len(r.Fill) != 1 || r.Fill[0] != "genre" {
			t.Fatalf("row fill = %v", r.Fill)
		}
		row[r.Files[0].ID] = r
	}
	apply := func(id string, replace string) {
		body := fmt.Sprintf(`{"choices":[{"row":%d,"candidate":0}],"fill":["album","genre","date","ids"],"replace":%s}`, row[id].ID, replace)
		if w := jsonRequest(t, e.h, "POST", "/api/artwork/results/apply", body, "secret"); w.Code != http.StatusAccepted {
			t.Fatalf("apply: %d %s", w.Code, w.Body)
		}
		e.wait()
	}
	apply(one, `[]`)
	got := e.record(one)
	if got["album"] != "Unknown Album" || got["genre"] != "Pop" || got["date"] != "" || got["audio.itunes_collection_id"] != "" || !e.hasCover(one) {
		t.Fatalf("narrowed apply wrote %v", got)
	}
	apply(two, `["album"]`)
	if got := e.record(two); got["album"] != "Found Two" || got["date"] != "" {
		t.Fatalf("replace tick wrote %v", got)
	}
}
