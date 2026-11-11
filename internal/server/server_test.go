package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// testServer builds a handler over a seeded store and returns it plus
// the on-disk media path and the id of the seeded "Alpha" file.
// testServer is the common fixture. Tests that need to observe server-side
// state (in-flight scans) use newTestServer instead.
func testServer(t *testing.T) (http.Handler, string, string) {
	t.Helper()
	_, h, media, id := newTestServer(t)
	return h, media, id
}

func newTestServer(t *testing.T) (*Server, http.Handler, string, string) {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()

	libPath := t.TempDir()
	media := filepath.Join(libPath, "CC", "Album", "5", "a.mp4")
	if err := os.MkdirAll(filepath.Dir(media), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(media, []byte("0123456789abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}

	lib := config.Library{
		ID: "clips", Name: "Clips", Path: libPath,
		Type: config.MediaTypeVideo,
	}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateLibraryStats(ctx, db.Library{
		ID: "clips", FileCount: 2, TotalSize: 100,
	}); err != nil {
		t.Fatal(err)
	}
	r5 := 5
	alpha := db.File{ID: db.NewID(), Library: "clips", Path: "CC/Album/5/a.mp4", Type: "video",
		Size: 16, Mtime: 1, LastSeen: 1, Title: "Alpha", Genre: "CC", Rating: &r5}
	if err := s.PutFile(ctx, alpha); err != nil {
		t.Fatal(err)
	}
	if err := s.PutFile(ctx, db.File{Library: "clips", Path: "AA/b.mp4",
		Type: "video", Size: 10, Mtime: 1, LastSeen: 1, Title: "Beta"}); err != nil {
		t.Fatal(err)
	}
	alphaID := alpha.ID

	srv, h := newServer(Options{Store: s, Token: "secret", ThumbDir: t.TempDir()})
	return srv, h, media, alphaID
}

func request(t *testing.T, h http.Handler, method, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestAuthRequired(t *testing.T) {
	h, _, id := testServer(t)
	for _, path := range []string{"/api/libraries", "/api/search", "/api/files/" + id, "/api/files/" + id + "/stream"} {
		if w := request(t, h, "GET", path, ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s without token: got %d, want 401", path, w.Code)
		}
		if w := request(t, h, "GET", path, "wrong"); w.Code != http.StatusUnauthorized {
			t.Errorf("%s with bad token: got %d, want 401", path, w.Code)
		}
	}
	if w := request(t, h, "GET", "/healthz", ""); w.Code != http.StatusOK {
		t.Errorf("healthz should not require auth: got %d", w.Code)
	}
}

func TestLoginSetsCookie(t *testing.T) {
	h, _, _ := testServer(t)
	req := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"token":"secret"}`))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("login: got %d", w.Code)
	}
	cookie := w.Result().Cookies()
	if len(cookie) == 0 || cookie[0].Name != sessionCookie || !cookie[0].HttpOnly {
		t.Fatalf("expected HttpOnly session cookie, got %v", cookie)
	}

	req = httptest.NewRequest("GET", "/api/libraries", nil)
	req.AddCookie(cookie[0])
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("cookie auth: got %d", w.Code)
	}

	req = httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"token":"nope"}`))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("bad login: got %d, want 401", w.Code)
	}
}

func TestLibraries(t *testing.T) {
	h, _, _ := testServer(t)
	w := request(t, h, "GET", "/api/libraries", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body)
	}
	var libs []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &libs); err != nil {
		t.Fatal(err)
	}
	if len(libs) != 1 || libs[0]["id"] != "clips" || libs[0]["mounted"] != true ||
		libs[0]["file_count"] != float64(2) {
		t.Fatalf("libraries: %v", libs)
	}
}

// searchResults unmarshals the paginated search payload's results.
func searchResults(t *testing.T, w *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	var resp struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Results
}

func TestSearchAndFile(t *testing.T) {
	h, _, alphaID := testServer(t)
	results := searchResults(t, request(t, h, "GET", "/api/search?genre=CC", "secret"))
	if len(results) != 1 || results[0]["title"] != "Alpha" {
		t.Fatalf("search: %v", results)
	}
	results = searchResults(t, request(t, h, "GET", "/api/search?missing=rating", "secret"))
	if len(results) != 1 || results[0]["title"] != "Beta" {
		t.Fatalf("missing search: %v", results)
	}
	results = searchResults(t, request(t, h, "GET", "/api/search?path_prefix=CC/Album", "secret"))
	if len(results) != 1 || results[0]["title"] != "Alpha" {
		t.Fatalf("path_prefix search: %v", results)
	}

	w := request(t, h, "GET", "/api/files/"+alphaID, "secret")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Alpha") {
		t.Fatalf("file detail: %d %s", w.Code, w.Body)
	}
	// Any unknown id (ids are now opaque strings) → 404.
	if w := request(t, h, "GET", "/api/files/0123456789abcdef01234567", "secret"); w.Code != http.StatusNotFound {
		t.Errorf("missing file: got %d, want 404", w.Code)
	}
	if w := request(t, h, "GET", "/api/files/nothere", "secret"); w.Code != http.StatusNotFound {
		t.Errorf("unknown id: got %d, want 404", w.Code)
	}
}

func TestTree(t *testing.T) {
	h, _, _ := testServer(t)
	var top []treeNode
	w := request(t, h, "GET", "/api/libraries/clips/tree", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("tree: got %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &top); err != nil {
		t.Fatal(err)
	}
	// Top level: AA (1 file, no subdirs) and CC (1 file, has subdirs).
	if len(top) != 2 {
		t.Fatalf("top level: %+v", top)
	}
	aa, cc := top[0], top[1]
	if aa.Name != "AA" || aa.Files != 1 || aa.HasChildren {
		t.Errorf("AA node: %+v", aa)
	}
	if cc.Name != "CC" || cc.Files != 1 || !cc.HasChildren {
		t.Errorf("CC node: %+v", cc)
	}

	// Drill into CC/Album → child "5".
	w = request(t, h, "GET", "/api/libraries/clips/tree?prefix=CC/Album", "secret")
	var lvl []treeNode
	json.Unmarshal(w.Body.Bytes(), &lvl)
	if len(lvl) != 1 || lvl[0].Name != "5" || lvl[0].Files != 1 {
		t.Fatalf("CC/Album level: %+v", lvl)
	}

	if w := request(t, h, "GET", "/api/libraries/nope/tree", "secret"); w.Code != http.StatusNotFound {
		t.Errorf("unknown library tree: got %d", w.Code)
	}
}

func TestStreamRange(t *testing.T) {
	h, _, alphaID := testServer(t)
	req := httptest.NewRequest("GET", "/api/files/"+alphaID+"/stream", nil)
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Range", "bytes=4-7")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "4567" {
		t.Fatalf("range request: %d %q", rec.Code, rec.Body.String())
	}
}

// TestStreamDownload verifies ?download=1 flips the inline stream into a save:
// same bytes, plus an attachment Content-Disposition naming the file.
func TestStreamDownload(t *testing.T) {
	h, _, id := testServer(t)
	w := request(t, h, "GET", "/api/files/"+id+"/stream?download=1", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("download: got %d", w.Code)
	}
	cd := w.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cd, "attachment;") || !strings.Contains(cd, `filename="a.mp4"`) {
		t.Fatalf("Content-Disposition: %q", cd)
	}
	if w.Body.String() != "0123456789abcdef" {
		t.Fatalf("body: %q", w.Body.String())
	}
	// Without the flag the stream stays inline (no attachment header).
	w = request(t, h, "GET", "/api/files/"+id+"/stream", "secret")
	if cd := w.Header().Get("Content-Disposition"); strings.HasPrefix(cd, "attachment") {
		t.Fatalf("plain stream should not be an attachment: %q", cd)
	}
}

// TestDownloadJPEGGuard covers the format guard: the fixture is an .mp4, which
// is not convertible, so the endpoint refuses it with 415. The actual HEIC→JPEG
// conversion needs a real HEIC fixture + libheif and is verified manually.
func TestDownloadJPEGGuard(t *testing.T) {
	h, _, id := testServer(t)
	if w := request(t, h, "GET", "/api/files/"+id+"/jpeg", "secret"); w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("jpeg on non-heic: got %d, want 415", w.Code)
	}
}

func TestPoints(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	if err := s.CreateLibrary(ctx, &config.Library{
		ID: "clips", Name: "Clips", Path: t.TempDir(), Type: config.MediaTypeVideo}); err != nil {
		t.Fatal(err)
	}
	geo := &db.GeoPoint{Type: "Point", Coordinates: []float64{-124.1, 41.0}}
	if err := s.PutFile(ctx, db.File{ID: db.NewID(), Library: "clips", Path: "a.mp4",
		Type: "video", GPS: geo, Mtime: 1, LastSeen: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutFile(ctx, db.File{ID: db.NewID(), Library: "clips", Path: "b.mp4",
		Type: "video", Mtime: 1, LastSeen: 1}); err != nil { // no GPS
		t.Fatal(err)
	}
	// Maintenance off: a test must not acquire a background ticker that
	// could fire a real scan underneath it.
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })

	w := request(t, h, "GET", "/api/libraries/clips/points", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("points: %d %s", w.Code, w.Body)
	}
	var resp struct {
		Points []db.MapPoint `json:"points"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Points) != 1 { // only the geotagged file
		t.Fatalf("want 1 point, got %d: %+v", len(resp.Points), resp.Points)
	}
	if p := resp.Points[0]; p.ID == "" || p.Lon != -124.1 || p.Lat != 41.0 {
		t.Errorf("point: %+v", p)
	}
	if w := request(t, h, "GET", "/api/libraries/nope/points", "secret"); w.Code != http.StatusNotFound {
		t.Errorf("unknown library: got %d, want 404", w.Code)
	}
}

// TestPointsScoped covers the map's whole reason for existing: the dots
// must describe the current result set, so the same filters the results
// list uses narrow them too. bbox is the exception — honoring it would
// shrink the map to the area already drawn.
func TestPointsScoped(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	if err := s.CreateLibrary(ctx, &config.Library{
		ID: "pics", Name: "Pics", Path: t.TempDir(), Type: config.MediaTypePhoto}); err != nil {
		t.Fatal(err)
	}
	// Two geotagged photos far apart, taken years apart.
	trip := &db.GeoPoint{Type: "Point", Coordinates: []float64{-156.5, 20.8}} // Maui
	home := &db.GeoPoint{Type: "Point", Coordinates: []float64{-122.4, 37.8}} // home
	if err := s.PutFile(ctx, db.File{ID: db.NewID(), Library: "pics", Path: "trip.jpg",
		Type: "photo", Date: "2026-06-15", GPS: trip, Mtime: 1, LastSeen: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutFile(ctx, db.File{ID: db.NewID(), Library: "pics", Path: "home.jpg",
		Type: "photo", Date: "2024-01-02", GPS: home, Mtime: 1, LastSeen: 1}); err != nil {
		t.Fatal(err)
	}
	// Maintenance off: a test must not acquire a background ticker that
	// could fire a real scan underneath it.
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })

	points := func(t *testing.T, query string) []db.MapPoint {
		t.Helper()
		w := request(t, h, "GET", "/api/libraries/pics/points"+query, "secret")
		if w.Code != http.StatusOK {
			t.Fatalf("points%s: %d %s", query, w.Code, w.Body)
		}
		var resp struct {
			Points []db.MapPoint `json:"points"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Points
	}

	if got := points(t, ""); len(got) != 2 {
		t.Fatalf("unfiltered: want 2 points, got %d: %+v", len(got), got)
	}
	// A date filter leaves only the trip.
	got := points(t, "?date_from=2026-01-01")
	if len(got) != 1 || got[0].Lon != -156.5 {
		t.Fatalf("date-scoped: want just the Maui point, got %+v", got)
	}
	// The same request with a bbox around home must still return the
	// date-matching point: bbox is ignored here, not intersected.
	got = points(t, "?date_from=2026-01-01&bbox=-123,37,-122,38")
	if len(got) != 1 || got[0].Lon != -156.5 {
		t.Fatalf("bbox must be ignored: got %+v", got)
	}
	// A filter matching nothing yields no dots (rather than the library).
	if got := points(t, "?date_from=2030-01-01"); len(got) != 0 {
		t.Fatalf("want no points, got %+v", got)
	}
	// Non-geotagged matches never appear, filter or no filter.
	if err := s.PutFile(ctx, db.File{ID: db.NewID(), Library: "pics", Path: "nogeo.jpg",
		Type: "photo", Date: "2026-06-16", Mtime: 1, LastSeen: 1}); err != nil {
		t.Fatal(err)
	}
	if got := points(t, "?date_from=2026-01-01"); len(got) != 1 {
		t.Fatalf("un-geotagged file leaked into points: %+v", got)
	}
}
