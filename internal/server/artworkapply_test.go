package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// TC-0228 stage 4: one-file lookup and apply. The catalogs are a fake under
// artlookup's guard (Config.Transport), so nothing here touches the network;
// the files are synthetic (ffmpeg sine) and the writes are real kid3 writes.
//
// ⚠️ The limiters are the process-wide ones (one iTunes request every 3 s),
// so these tests keep iTunes requests few: placeholder-album files (one song
// search each), and applies driven by refs the test signs itself.

const (
	fakeCollection = "1440833001"
	fakeStoredID   = "1440833777"
	fakeArtURL     = "https://is1-ssl.mzstatic.com/image/thumb/Music/fake/100x100bb.jpg"
)

// fakeCatalog answers iTunes song search and id lookup, and serves the
// picture from mzstatic.
type fakeCatalog struct {
	mu      sync.Mutex
	hits    []string
	picture []byte
}

func (c *fakeCatalog) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.hits = append(c.hits, req.URL.Host+req.URL.Path)
	pic := c.picture
	c.mu.Unlock()
	rec := httptest.NewRecorder()
	switch {
	case req.URL.Host == "itunes.apple.com" && req.URL.Path == "/search":
		rec.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(rec, `{"resultCount":1,"results":[{"wrapperType":"track","collectionId":%s,
			"collectionName":"Real Album","artistName":"Test Artist","trackName":"Test Song",
			"artworkUrl100":%q,"primaryGenreName":"Pop","releaseDate":"2014-03-01T08:00:00Z"}]}`,
			fakeCollection, fakeArtURL)
	case req.URL.Host == "itunes.apple.com" && req.URL.Path == "/lookup":
		rec.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(rec, `{"resultCount":1,"results":[{"wrapperType":"collection","collectionId":%s,
			"collectionName":"Stored Album","artistName":"Test Artist",
			"artworkUrl100":%q,"primaryGenreName":"Rock","releaseDate":"2001-01-01T08:00:00Z"}]}`,
			req.URL.Query().Get("id"), fakeArtURL)
	case strings.HasSuffix(req.URL.Host, ".mzstatic.com"):
		rec.Header().Set("Content-Type", "image/jpeg")
		rec.Write(pic)
	default:
		rec.WriteHeader(http.StatusNotFound)
	}
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func (c *fakeCatalog) count(prefix string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, h := range c.hits {
		if strings.HasPrefix(h, prefix) {
			n++
		}
	}
	return n
}

type lookupEnv struct {
	t     *testing.T
	s     *Server
	h     http.Handler
	store *db.Store
	dir   string
	lib   *config.Library
	cat   *fakeCatalog
}

func newLookupEnv(t *testing.T) *lookupEnv {
	t.Helper()
	store := mtest.Store(t)
	ctx := context.Background()
	dir := t.TempDir()
	lib := config.Library{ID: "music", Name: "Music", Path: dir, Type: config.MediaTypeAudio}
	if err := store.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetLibrary(ctx, "music")
	if err != nil {
		t.Fatal(err)
	}
	s, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { s.Close() })
	cat := &fakeCatalog{picture: solid(t, "jpeg", 600, 600, green)}
	s.artlookup = artlookup.New(artlookup.Config{Version: APIVersion, Transport: cat})
	return &lookupEnv{t: t, s: s, h: h, store: store, dir: dir, lib: got, cat: cat}
}

func (e *lookupEnv) enable(fill string) {
	e.t.Helper()
	body := `{"artwork_lookup":{"enabled":true}}`
	if fill != "" {
		body = `{"artwork_lookup":{"enabled":true,"fill":` + fill + `}}`
	}
	if w := jsonRequest(e.t, e.h, "PATCH", "/api/setup", body, "secret"); w.Code != http.StatusOK {
		e.t.Fatalf("enable: %d %s", w.Code, w.Body)
	}
}

// synthTagged writes a 1 s tone with tags; an empty value is left out.
func synthTagged(t *testing.T, path string, tags map[string]string) {
	t.Helper()
	args := []string{"-v", "error", "-f", "lavfi", "-i", "sine=frequency=330:duration=1"}
	if strings.HasSuffix(path, ".m4a") {
		args = append(args, "-c:a", "aac")
	}
	for k, v := range tags {
		if v != "" {
			args = append(args, "-metadata", k+"="+v)
		}
	}
	args = append(args, "-y", path)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Skipf("synthesizing %s: %v: %s", filepath.Base(path), err, out)
	}
}

const threeLineComment = "first line\nsecond line\nthird line"

// add writes a tagged file and indexes it.
func (e *lookupEnv) add(name string, tags map[string]string) (string, string) {
	e.t.Helper()
	abs := filepath.Join(e.dir, name)
	synthTagged(e.t, abs, tags)
	f := db.File{ID: db.NewID(), Library: "music", Path: name, Type: "audio", LastSeen: 1}
	if err := e.store.PutFile(context.Background(), f); err != nil {
		e.t.Fatal(err)
	}
	if _, _, err := scan.RefreshFile(context.Background(), e.store, *e.lib, f.ID); err != nil {
		e.t.Fatalf("extracting %s: %v", name, err)
	}
	return f.ID, abs
}

func singleTags() map[string]string {
	return map[string]string{
		"title": "Test Song", "artist": "Test Artist", "album": "Unknown Album",
		"genre": "Other", "comment": threeLineComment,
	}
}

func (e *lookupEnv) ref(id string, c candidateRef) string {
	c.File, c.Issued = id, time.Now().Unix()
	if c.Source == "" {
		c.Source, c.ID, c.ImageURL = artlookup.SourceITunes, fakeCollection, strings.Replace(fakeArtURL, "100x100", "600x600", 1)
	}
	return e.s.signRef(c)
}

func (e *lookupEnv) apply(id, body, token string) *httptest.ResponseRecorder {
	return jsonRequest(e.t, e.h, "POST", "/api/files/"+id+"/artwork/apply", body, token)
}

func applyBody(ref string, extra string) string {
	b := `{"ref":"` + ref + `"`
	if extra != "" {
		b += "," + extra
	}
	return b + "}"
}

func (e *lookupEnv) record(id string) recordSnap {
	e.t.Helper()
	snap, err := e.s.snapRecord(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return snap
}

// TestArtworkLookupCandidatesAndApply: the whole one-file path on every
// format: the candidates say what each would write beside the file's values,
// and applying one writes the missing or placeholder fields, the picture
// and the catalog id, leaving every other tag (a three-line comment among
// them) and the audio as they were.
func TestArtworkLookupCandidatesAndApply(t *testing.T) {
	requireKid3(t)
	e := newLookupEnv(t)
	e.enable("")

	for i, name := range []string{"a.mp3", "b.m4a", "c.flac"} {
		t.Run(name, func(t *testing.T) {
			e.t = t
			id, abs := e.add(name, singleTags())
			if i == 1 {
				// A stored id is looked up first, and still the text search runs.
				if err := tagwrite.Write(abs, tagwrite.Fields{ITunesCollectionID: ptr(fakeStoredID)}); err != nil {
					t.Fatal(err)
				}
				if _, _, err := scan.RefreshFile(context.Background(), e.store, *e.lib, id); err != nil {
					t.Fatal(err)
				}
			}
			audioBefore := audioMD5(t, abs)

			w := jsonRequest(t, e.h, "GET", "/api/files/"+id+"/artwork/candidates", "", "secret")
			if w.Code != http.StatusOK {
				t.Fatalf("candidates: %d %s", w.Code, w.Body)
			}
			var got artworkCandidatesView
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.File.Album != "Unknown Album" || got.File.Genre != "Other" || got.File.HasCover {
				t.Errorf("file = %+v", got.File)
			}
			want := 1
			if i == 1 {
				want = 2
				if got.Candidates[0].ID != fakeStoredID || !got.Candidates[0].ByID || got.Candidates[0].Tier != artlookup.TierExact {
					t.Errorf("stored id not first: %+v", got.Candidates[0])
				}
			}
			if len(got.Candidates) != want {
				t.Fatalf("%d candidates, want %d: %s", len(got.Candidates), want, w.Body)
			}
			c := got.Candidates[len(got.Candidates)-1]
			if c.ID != fakeCollection || c.Tier != artlookup.TierExact || c.Ref == "" ||
				!strings.Contains(c.ImageURL, "600x600") || c.ThumbURL == "" {
				t.Errorf("candidate = %+v", c)
			}
			byField := map[string]artworkChange{}
			for _, ch := range c.Changes {
				byField[ch.Field] = ch
			}
			for f, v := range map[string]string{"album": "Real Album", "genre": "Pop", "date": "2014", "itunes_collection_id": fakeCollection} {
				if ch := byField[f]; ch.Value != v || !ch.Fills {
					t.Errorf("change %s = %+v, want %q filling", f, ch, v)
				}
			}

			w = e.apply(id, applyBody(c.Ref, ""), "secret")
			if w.Code != http.StatusOK {
				t.Fatalf("apply: %d %s", w.Code, w.Body)
			}
			var res artworkApplyResult
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(res.Wrote.Fields, []string{"album", "genre", "date"}) || !res.Wrote.Picture ||
				!slices.Equal(res.Wrote.IDs, []string{"itunes_collection_id"}) {
				t.Errorf("wrote = %+v", res.Wrote)
			}
			rec := e.record(id)
			for k, v := range map[string]string{
				"album": "Real Album", "genre": "Pop", "date": "2014", "audio.has_cover": "true",
				"audio.itunes_collection_id": fakeCollection, "comment": threeLineComment,
				"title": "Test Song", "artist": "Test Artist",
			} {
				if rec[k] != v {
					t.Errorf("record %s = %q, want %q", k, rec[k], v)
				}
			}
			if n := pictureCount(t, abs); n != 1 {
				t.Errorf("%d pictures", n)
			}
			if audioMD5(t, abs) != audioBefore {
				t.Error("the audio changed")
			}
			assertNoLeftovers(t, e.dir)
		})
	}
}

func ptr(s string) *string { return &s }

// TestArtworkLookupApplyID3v1Only: an MP3 tagged only in ID3v1, with Latin-1
// text ffprobe cannot decode, applies without tripping the record guard and
// keeps its title and track.
func TestArtworkLookupApplyID3v1Only(t *testing.T) {
	requireKid3(t)
	e := newLookupEnv(t)
	e.enable("")
	id, abs := e.add("a.mp3", nil)
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=1",
		"-id3v2_version", "0", "-y", abs).CombinedOutput(); err != nil {
		t.Skipf("synthesizing: %v: %s", err, out)
	}
	tag := make([]byte, 128)
	copy(tag, "TAG")
	copy(tag[3:], "Caf\xe9 Song")
	copy(tag[33:], "Test Artist")
	tag[126], tag[127] = 3, 255
	data, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, append(data, tag...), 0o644); err != nil {
		t.Fatal(err)
	}

	w := e.apply(id, applyBody(e.ref(id, candidateRef{Album: "Real Album", Genre: "Pop", Year: "2014"}), ""), "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", w.Code, w.Body)
	}
	got := e.record(id)
	for k, v := range map[string]string{"title": "Café Song", "artist": "Test Artist", "audio.track": "3",
		"genre": "Pop", "audio.has_cover": "true", "audio.itunes_collection_id": fakeCollection} {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

// TestArtworkLookupApplyKeepsPresentValues: a present album or genre is kept
// unless replace names it; a replaced one is written; and applying again
// replaces the picture (one file always replaces) without adding one.
func TestArtworkLookupApplyKeepsPresentValues(t *testing.T) {
	requireKid3(t)
	e := newLookupEnv(t)
	e.enable("")
	tags := singleTags()
	tags["album"], tags["genre"], tags["date"] = "My Album", "Jazz", "1999"
	id, abs := e.add("k.mp3", tags)
	ref := e.ref(id, candidateRef{Album: "Real Album", Genre: "Pop", Year: "2014"})

	w := e.apply(id, applyBody(ref, `"replace":["album"]`), "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", w.Code, w.Body)
	}
	var res artworkApplyResult
	json.Unmarshal(w.Body.Bytes(), &res)
	if !slices.Equal(res.Wrote.Fields, []string{"album"}) || !slices.Equal(res.Kept, []string{"genre", "date"}) {
		t.Errorf("wrote %v, kept %v", res.Wrote.Fields, res.Kept)
	}
	rec := e.record(id)
	if rec["album"] != "Real Album" || rec["genre"] != "Jazz" || rec["date"] != "1999" {
		t.Errorf("record = %v", rec)
	}

	// Again, picture only: the cover is replaced, never a second added.
	time.Sleep(time.Second) // the thumbnail cache key is whole-second mtime
	e.cat.mu.Lock()
	e.cat.picture = solid(t, "png", 500, 500, yellow)
	e.cat.mu.Unlock()
	other := e.ref(id, candidateRef{Source: artlookup.SourceITunes, ID: "1440833999",
		ImageURL: strings.Replace(fakeArtURL, "100x100", "600x600", 1), Album: "Another"})
	if w := e.apply(id, applyBody(other, `"fill":[]`), "secret"); w.Code != http.StatusOK {
		t.Fatalf("picture only: %d %s", w.Code, w.Body)
	}
	if n := pictureCount(t, abs); n != 1 {
		t.Errorf("%d pictures after a replace", n)
	}
	if rec := e.record(id); rec["audio.itunes_collection_id"] != fakeCollection || rec["album"] != "Real Album" {
		t.Errorf("fill [] wrote more than the picture: %v", rec)
	}
}

// TestArtworkLookupGuardTrips: a write that changes a field it did not ask
// for (here the title, changed behind its back; not the comment, because
// ffmpeg tags a synthetic mp3's comment as TXXX:comment, which kid3's
// comment frame does not replace) stops the apply after that
// step, with the difference, and nothing after it is written.
func TestArtworkLookupGuardTrips(t *testing.T) {
	requireKid3(t)
	e := newLookupEnv(t)
	e.enable("")
	id, abs := e.add("g.mp3", singleTags())
	e.s.artworkWriteHook = func(step string, wt *writeTarget) {
		if step != "fields" {
			return
		}
		if err := tagwrite.Write(wt.abs, tagwrite.Fields{Title: ptr("rewritten")}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := scan.RefreshFile(context.Background(), e.store, *e.lib, id); err != nil {
			t.Fatal(err)
		}
	}
	w := e.apply(id, applyBody(e.ref(id, candidateRef{Album: "Real Album"}), ""), "secret")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("apply: %d %s, want 500 with the guard", w.Code, w.Body)
	}
	var f applyFailure
	if err := json.Unmarshal(w.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	if f.Guard == nil || f.Guard.Step != "fields" || len(f.Guard.Diff) != 1 ||
		f.Guard.Diff[0].Field != "title" || f.Guard.Diff[0].Before != "Test Song" || f.Guard.Diff[0].After != "rewritten" {
		t.Fatalf("guard = %+v", f.Guard)
	}
	if !slices.Equal(f.Wrote.Fields, []string{"album"}) || f.Wrote.Picture {
		t.Errorf("wrote = %+v: the picture must not follow a trip", f.Wrote)
	}
	if n := pictureCount(t, abs); n != 0 {
		t.Errorf("%d pictures after a trip", n)
	}
	if e.cat.count("is1-ssl.mzstatic.com") != 1 {
		t.Errorf("picture fetched %d times", e.cat.count("is1-ssl.mzstatic.com"))
	}
}

// TestArtworkLookupGates: every refusal, and none of them changes the file or
// reaches a catalog. While off, both routes are 409; a viewer is 403 first;
// a fill outside the admin's ceiling is 422.
func TestArtworkLookupGates(t *testing.T) {
	requireKid3(t)
	e := newLookupEnv(t)
	id, abs := e.add("x.mp3", singleTags())
	hash := fileHash(t, abs)
	ref := e.ref(id, candidateRef{Album: "Real Album"})
	cand := "/api/files/" + id + "/artwork/candidates"

	// Off.
	if w := jsonRequest(t, e.h, "GET", cand, "", "secret"); w.Code != http.StatusConflict ||
		!strings.Contains(w.Body.String(), "turned off") {
		t.Errorf("candidates while off: %d %s", w.Code, w.Body)
	}
	if w := e.apply(id, applyBody(ref, ""), "secret"); w.Code != http.StatusConflict {
		t.Errorf("apply while off: %d %s", w.Code, w.Body)
	}

	// A viewer is refused before the switch is even read.
	createUser(t, e.h, `{"username":"viewer1","password":"passphrase1","roles":{"music":"viewer"}}`)
	viewer := login(t, e.h, "viewer1", "passphrase1")
	if w := jsonReq(t, e.h, "GET", cand, "", viewer); w.Code != http.StatusForbidden {
		t.Errorf("viewer candidates: %d", w.Code)
	}

	e.enable(`["album","date"]`)
	if w := jsonReq(t, e.h, "POST", "/api/files/"+id+"/artwork/apply", applyBody(ref, ""), viewer); w.Code != http.StatusForbidden {
		t.Errorf("viewer apply: %d", w.Code)
	}

	// A video record is not audio; an ogg cannot take a cover.
	for _, c := range []struct{ name, typ string }{{"v.mp4", "video"}, {"o.ogg", "audio"}} {
		os.WriteFile(filepath.Join(e.dir, c.name), []byte("x"), 0o644)
		other := db.File{ID: db.NewID(), Library: "music", Path: c.name, Type: c.typ, LastSeen: 1}
		if err := e.store.PutFile(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		want := map[string]int{"video": http.StatusBadRequest, "audio": http.StatusUnsupportedMediaType}[c.typ]
		if w := jsonRequest(t, e.h, "GET", "/api/files/"+other.ID+"/artwork/candidates", "", "secret"); w.Code != want {
			t.Errorf("%s candidates: %d %s, want %d", c.name, w.Code, w.Body, want)
		}
	}

	other, _ := e.add("y.mp3", singleTags())
	tampered := strings.Replace(ref, ".", "x.", 1)
	for _, c := range []struct {
		name, body string
		want       int
	}{
		{"genre is not allowed here", applyBody(ref, `"fill":["genre"]`), http.StatusUnprocessableEntity},
		{"comment is never a fill field", applyBody(ref, `"fill":["comment"]`), http.StatusUnprocessableEntity},
		{"a tampered ref", applyBody(tampered, ""), http.StatusUnprocessableEntity},
		{"another file's ref", applyBody(e.ref(other, candidateRef{Album: "Real Album"}), ""), http.StatusUnprocessableEntity},
		{"no ref", `{}`, http.StatusUnprocessableEntity},
		{"replace outside fill", applyBody(ref, `"fill":["date"],"replace":["album"]`), http.StatusBadRequest},
		{"replace of the ids", applyBody(ref, `"replace":["ids"]`), http.StatusBadRequest},
		{"not JSON", `nope`, http.StatusBadRequest},
	} {
		if w := e.apply(id, c.body, "secret"); w.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, w.Code, w.Body, c.want)
		}
	}

	// An expired ref.
	old := candidateRef{File: id, Issued: time.Now().Add(-candidateRefTTL - time.Minute).Unix(),
		Source: artlookup.SourceITunes, ImageURL: fakeArtURL}
	if w := e.apply(id, applyBody(e.s.signRef(old), ""), "secret"); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("expired ref: %d", w.Code)
	}

	// A picture the check refuses (too small): nothing is written.
	e.cat.mu.Lock()
	e.cat.picture = solid(t, "jpeg", 100, 100, green)
	e.cat.mu.Unlock()
	if w := e.apply(id, applyBody(ref, ""), "secret"); w.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(w.Body.String(), "nothing was changed") {
		t.Errorf("small picture: %d %s", w.Code, w.Body)
	}

	// Two pictures: refused before anything is fetched.
	synthAudioTwoPictures(t, e.dir, "two.mp3", 300, 320)
	two, _ := e.addExisting("two.mp3")
	before := e.cat.count("is1-ssl.mzstatic.com")
	if w := e.apply(two, applyBody(e.ref(two, candidateRef{Album: "Real Album"}), ""), "secret"); w.Code != http.StatusConflict {
		t.Errorf("two pictures: %d %s", w.Code, w.Body)
	}
	if e.cat.count("is1-ssl.mzstatic.com") != before {
		t.Error("a two-picture file's candidate picture was fetched")
	}

	// Offline: the library's folder is gone.
	if fileHash(t, abs) != hash {
		t.Error("a refused request modified the file")
	}
	if e.cat.count("itunes.apple.com") != 0 {
		t.Errorf("%d iTunes requests from refusals", e.cat.count("itunes.apple.com"))
	}
	moved := e.dir + "-away"
	if err := os.Rename(e.dir, moved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Rename(moved, e.dir) })
	e.cat.mu.Lock()
	e.cat.picture = solid(t, "jpeg", 600, 600, green)
	e.cat.mu.Unlock()
	if w := e.apply(id, applyBody(ref, ""), "secret"); w.Code != http.StatusConflict ||
		!strings.Contains(w.Body.String(), "offline") {
		t.Errorf("offline: %d %s", w.Code, w.Body)
	}
}

// addExisting indexes a file already on disk.
func (e *lookupEnv) addExisting(name string) (string, string) {
	e.t.Helper()
	f := db.File{ID: db.NewID(), Library: "music", Path: name, Type: "audio", LastSeen: 1}
	if err := e.store.PutFile(context.Background(), f); err != nil {
		e.t.Fatal(err)
	}
	if _, _, err := scan.RefreshFile(context.Background(), e.store, *e.lib, f.ID); err != nil {
		e.t.Fatal(err)
	}
	return f.ID, filepath.Join(e.dir, name)
}

// TestArtworkLookupTrashGate: a record that points into the library's trash
// is refused, like every other write path refuses it.
func TestArtworkLookupTrashGate(t *testing.T) {
	requireKid3(t)
	e := newLookupEnv(t)
	e.enable("")
	if err := os.MkdirAll(filepath.Join(e.dir, ".tc-trash"), 0o755); err != nil {
		t.Fatal(err)
	}
	synthTagged(t, filepath.Join(e.dir, ".tc-trash", "t.mp3"), singleTags())
	f := db.File{ID: db.NewID(), Library: "music", Path: ".tc-trash/t.mp3", Type: "audio", LastSeen: 1}
	if err := e.store.PutFile(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	if w := e.apply(f.ID, applyBody(e.ref(f.ID, candidateRef{Album: "Real Album"}), ""), "secret"); w.Code != http.StatusConflict ||
		!strings.Contains(w.Body.String(), "trash") {
		t.Errorf("trashed: %d %s", w.Code, w.Body)
	}
}

// TestLookupFailedRateLimit: a catalog still refusing after the backoff is a
// 429 naming the host, with nothing changed.
func TestLookupFailedRateLimit(t *testing.T) {
	w := httptest.NewRecorder()
	lookupFailed(w, fmt.Errorf("wrapped: %w", &artlookup.RateLimitError{Host: "itunes.apple.com"}))
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"rate_limited":"itunes.apple.com"`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	lookupFailed(w, fmt.Errorf("connection refused"))
	if w.Code != http.StatusBadGateway {
		t.Errorf("other error: %d", w.Code)
	}
}

func TestGuardDiff(t *testing.T) {
	before := recordSnap{"comment": "c", "album": "Unknown Album", "audio.has_cover": ""}
	after := recordSnap{"comment": "c", "album": "Real Album", "audio.has_cover": ""}
	if d := guardDiff(before, after, map[string]string{"album": "Real Album"}); len(d) != 0 {
		t.Errorf("expected change tripped: %v", d)
	}
	if d := guardDiff(before, after, map[string]string{"album": "Other"}); len(d) != 1 || d[0].Expected == nil {
		t.Errorf("wrong value not caught: %v", d)
	}
	if d := guardDiff(before, after, nil); len(d) != 1 || d[0].Field != "album" {
		t.Errorf("unasked change not caught: %v", d)
	}
}

func TestFillsWithoutReplace(t *testing.T) {
	for _, c := range []struct {
		field, cur string
		want       bool
	}{
		{"album", "", true}, {"album", "Unknown Album", true}, {"album", "Real", false},
		{"genre", "Other", true}, {"genre", "unknown", true}, {"genre", "Rock", false},
		{"date", "", true}, {"date", "1999", false},
	} {
		if got := fillsWithoutReplace(c.field, c.cur); got != c.want {
			t.Errorf("%s %q = %v", c.field, c.cur, got)
		}
	}
}
