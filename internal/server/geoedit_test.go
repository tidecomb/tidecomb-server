package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/geo"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/photowrite"
	"github.com/tidecomb/tidecomb-server/internal/search"
)

// The Barcelona coordinate, and a southern-hemisphere one. Asymmetric on
// purpose: swapping latitude and longitude, or losing a sign, changes the
// answer rather than coincidentally passing.
const (
	geoLat = 41.40338
	geoLon = 2.17403
	geoTxt = "41.40338, 2.17403"
)

func patchJSON(t *testing.T, h http.Handler, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	buf, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("PATCH", path, bytes.NewReader(buf))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// geoServer stands up a photo library of synthesized jpegs, none of which
// carry coordinates — the state this whole feature exists to fix.
func geoServer(t *testing.T, names ...string) (http.Handler, *db.Store, string, map[string]db.File) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if !photowrite.Available() {
		t.Skip("exiftool not available")
	}
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()

	lib := config.Library{ID: "photos", Name: "Photos", Path: libPath, Type: config.MediaTypePhoto}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	files := map[string]db.File{}
	for _, name := range names {
		src := filepath.Join(libPath, name)
		if out, err := exec.Command("ffmpeg", "-v", "error",
			"-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", src).CombinedOutput(); err != nil {
			t.Skipf("synthesizing %s: %v: %s", name, err, out)
		}
		f := db.File{ID: db.NewID(), Library: "photos", Path: name, Type: "photo", LastSeen: 1}
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
		files[name] = f
	}

	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return h, s, libPath, files
}

// storedCoords reads what the database believes, which is what search and the
// map answer from. It is derived from doc.gps, so it is only right if the
// re-extract after the write actually happened.
func storedCoords(t *testing.T, s *db.Store, id string) (float64, float64, bool) {
	t.Helper()
	rs, _, err := search.Run(context.Background(), s, search.Query{ID: id})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(rs) != 1 {
		t.Fatalf("search by id: got %d results, want 1", len(rs))
	}
	if rs[0].GPSLat == nil || rs[0].GPSLon == nil {
		return 0, 0, false
	}
	return *rs[0].GPSLat, *rs[0].GPSLon, true
}

func missingGPS(t *testing.T, s *db.Store) []string {
	t.Helper()
	rs, _, err := search.Run(context.Background(), s,
		search.Query{Library: "photos", Missing: []string{"gps"}})
	if err != nil {
		t.Fatalf("missing=gps: %v", err)
	}
	var out []string
	for _, r := range rs {
		out = append(out, r.Path)
	}
	return out
}

func nearly(a, b float64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d < 1e-6
}

// TestSetLocationSingleFile is the round trip the feature rests on: a
// coordinate sent to the API reaches the file, and the database — which is
// derived from the file, never written directly — agrees with it afterwards.
func TestSetLocationSingleFile(t *testing.T) {
	h, s, _, files := geoServer(t, "a.jpg")
	id := files["a.jpg"].ID

	if got := missingGPS(t, s); len(got) != 1 {
		t.Fatalf("before: missing=gps should list the file, got %v", got)
	}

	w := patchJSON(t, h, "/api/files/"+id, "secret", map[string]any{"gps": geoTxt})
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH gps: code %d: %s", w.Code, w.Body)
	}

	lat, lon, ok := storedCoords(t, s, id)
	if !ok {
		t.Fatal("the record has no coordinates after the edit — the re-extract did not happen")
	}
	if !nearly(lat, geoLat) || !nearly(lon, geoLon) {
		t.Errorf("stored (%v, %v), want (%v, %v)", lat, lon, geoLat, geoLon)
	}
	if got := missingGPS(t, s); len(got) != 0 {
		t.Errorf("after: missing=gps still lists %v", got)
	}

	// Clearing puts it back, which is what makes a mistaken edit fixable.
	if w := patchJSON(t, h, "/api/files/"+id, "secret",
		map[string]any{"gps": ""}); w.Code != http.StatusOK {
		t.Fatalf("PATCH clear: code %d: %s", w.Code, w.Body)
	}
	if _, _, ok := storedCoords(t, s, id); ok {
		t.Error("coordinates survived being cleared")
	}
	if got := missingGPS(t, s); len(got) != 1 {
		t.Errorf("after clear: missing=gps should list the file again, got %v", got)
	}
}

// A malformed coordinate is refused before any file is touched, so a bad
// paste cannot half-apply across a selection.
func TestSetLocationRejectsBadInput(t *testing.T) {
	h, s, _, files := geoServer(t, "a.jpg")
	id := files["a.jpg"].ID
	for _, bad := range []string{"41.40338", "91, 0", `41°24'N 2°10'E`, "somewhere"} {
		w := patchJSON(t, h, "/api/files/"+id, "secret", map[string]any{"gps": bad})
		if w.Code != http.StatusBadRequest {
			t.Errorf("PATCH gps=%q: code %d, want 400 (%s)", bad, w.Code, w.Body)
		}
	}
	if _, _, ok := storedCoords(t, s, id); ok {
		t.Error("a rejected edit wrote coordinates anyway")
	}
}

// mixedGeoServer builds a `mixed` library holding real synthesized files,
// chosen by extension: .jpg a photo, .mp4/.mov a video, .m4a audio. It exists
// because a location edit is now kind-dependent in three directions, and the
// motivating workflow — a holiday folder — is precisely a mixed one.
func mixedGeoServer(t *testing.T, names ...string) (http.Handler, *db.Store, string, map[string]db.File) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if !photowrite.Available() {
		t.Skip("exiftool not available")
	}
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()

	lib := config.Library{ID: "trip", Name: "Trip", Path: libPath, Type: config.MediaTypeMixed}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	files := map[string]db.File{}
	for _, name := range names {
		src := filepath.Join(libPath, name)
		var args []string
		kind := "photo"
		switch filepath.Ext(name) {
		case ".jpg", ".png":
			args = []string{"-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", src}
		case ".m4a":
			kind = "audio"
			args = []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=1", src}
		default:
			kind = "video"
			args = []string{"-f", "lavfi", "-i", "testsrc=d=1:s=64x64", "-pix_fmt", "yuv420p", src}
		}
		if out, err := exec.Command("ffmpeg", append([]string{"-v", "error"}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("synthesizing %s: %v: %s", name, err, out)
		}
		f := db.File{ID: db.NewID(), Library: "trip", Path: name, Type: kind, LastSeen: 1}
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
		files[name] = f
	}
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return h, s, libPath, files
}

// TestSetLocationOnVideoIsAccepted replaces a test that asserted the opposite.
//
// ⚠️ This used to be TestSetLocationOnVideoIsRejected, pinning a 400 on the
// recorded grounds that the tag writer could not reach the atom holding a
// video's location, so accepting the field "would look like an edit that
// worked until the next scan discarded it". The premise was wrong: kid3
// cannot reach it, but exiftool can — and the point of this test is that the
// value survives the re-extract. See photowrite.WriteLocation.
func TestSetLocationOnVideoIsAccepted(t *testing.T) {
	h, s, _, files := mixedGeoServer(t, "clip.mp4")
	id := files["clip.mp4"].ID
	w := patchJSON(t, h, "/api/files/"+id, "secret", map[string]any{"gps": geoTxt})
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH gps on a video: code %d, want 200 (%s)", w.Code, w.Body)
	}
	// Asserts the database, which is rebuilt by re-reading the file — so this
	// is about the bytes on disk, not about the request that was sent.
	lat, lon, ok := storedCoords(t, s, id)
	if !ok {
		t.Fatal("no coordinates stored after writing a location to a video")
	}
	wantLat, wantLon, err := geo.ParseCoordinates(geoTxt)
	if err != nil {
		t.Fatal(err)
	}
	if !nearly(lat, wantLat) || !nearly(lon, wantLon) {
		t.Errorf("stored (%v, %v), want (%v, %v)", lat, lon, wantLat, wantLon)
	}
}

// A capture location on a music file is not a fact about anything, so audio
// still rejects it — and the error names the field.
func TestSetLocationOnAudioIsRejected(t *testing.T) {
	h, _, _, files := mixedGeoServer(t, "song.m4a")
	w := patchJSON(t, h, "/api/files/"+files["song.m4a"].ID, "secret",
		map[string]any{"gps": geoTxt})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PATCH gps on audio: code %d, want 400 (%s)", w.Code, w.Body)
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("gps")) {
		t.Errorf("the error should name the field: %s", w.Body)
	}
}

// TestBatchSetLocationOnMixedFolder is the workflow this change exists for:
// a folder of photos and video from one event, geotagged in a single edit.
// Before 2026-08-27 the video half of such a selection was skipped, and there
// was no way to give it a location at all.
func TestBatchSetLocationOnMixedFolder(t *testing.T) {
	h, s, _, files := mixedGeoServer(t, "a.jpg", "b.jpg", "clip1.mp4", "clip2.mov", "song.m4a")

	w := postJSON(t, h, "/api/files/batch", "secret", map[string]any{
		"selector": map[string]any{"query": map[string]any{"library": "trip"}},
		"patch":    map[string]any{"gps": geoTxt},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("batch: code %d: %s", w.Code, w.Body)
	}
	var res batchResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	// Four of the five: the audio file is skipped, with a reason.
	if res.Updated != 4 {
		t.Fatalf("updated=%d, want 4 (failed=%+v skipped=%+v)", res.Updated, res.Failed, res.Skipped)
	}
	if len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0].Reason, "audio") {
		t.Errorf("want one skip naming audio, got %+v", res.Skipped)
	}

	wantLat, wantLon, err := geo.ParseCoordinates(geoTxt)
	if err != nil {
		t.Fatal(err)
	}
	// ⚠️ Assert every kind independently. Photos and video take different
	// writers and different re-extract paths, so one working says nothing
	// about the other.
	for _, name := range []string{"a.jpg", "b.jpg", "clip1.mp4", "clip2.mov"} {
		lat, lon, ok := storedCoords(t, s, files[name].ID)
		if !ok {
			t.Errorf("%s: no coordinates stored", name)
			continue
		}
		if !nearly(lat, wantLat) || !nearly(lon, wantLon) {
			t.Errorf("%s: stored (%v, %v), want (%v, %v)", name, lat, lon, wantLat, wantLon)
		}
	}
	if _, _, ok := storedCoords(t, s, files["song.m4a"].ID); ok {
		t.Error("the audio file was given a location, which it should never be")
	}
}

// TestBatchSetLocation is the workflow the feature is for: paste one
// coordinate onto every photo that is missing one, selected by that very
// filter.
func TestBatchSetLocation(t *testing.T) {
	h, s, _, files := geoServer(t, "a.jpg", "b.jpg", "c.jpg")

	// Give c.jpg a location up front, so the selection is "the ones that
	// still need it" rather than "everything".
	cid := files["c.jpg"].ID
	if w := patchJSON(t, h, "/api/files/"+cid, "secret",
		map[string]any{"gps": "-33.8688, -151.2093"}); w.Code != http.StatusOK {
		t.Fatalf("seeding c.jpg: %d %s", w.Code, w.Body)
	}

	body := map[string]any{
		"selector": map[string]any{"query": map[string]any{
			"library": "photos",
			"missing": "gps",
		}},
		"patch": map[string]any{"gps": geoTxt},
	}
	w := postJSON(t, h, "/api/files/batch", "secret", body)
	if w.Code != http.StatusOK {
		t.Fatalf("batch: code %d: %s", w.Code, w.Body)
	}
	var res batchResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Updated != 2 {
		t.Fatalf("updated=%d, want 2 (failed=%+v skipped=%+v)", res.Updated, res.Failed, res.Skipped)
	}

	for _, name := range []string{"a.jpg", "b.jpg"} {
		lat, lon, ok := storedCoords(t, s, files[name].ID)
		if !ok {
			t.Errorf("%s: no coordinates in the record — the bulk path did not re-extract", name)
			continue
		}
		if !nearly(lat, geoLat) || !nearly(lon, geoLon) {
			t.Errorf("%s: stored (%v, %v), want (%v, %v)", name, lat, lon, geoLat, geoLon)
		}
	}
	// The file that already had a location was not in the selection and must
	// keep its own, not acquire everyone else's.
	if lat, lon, ok := storedCoords(t, s, cid); !ok || !nearly(lat, -33.8688) || !nearly(lon, -151.2093) {
		t.Errorf("c.jpg: got (%v, %v, %v), want its original southern coordinate", lat, lon, ok)
	}
	if got := missingGPS(t, s); len(got) != 0 {
		t.Errorf("missing=gps should now be empty, got %v", got)
	}
}

// TestBatchSelectorHonoursEveryFilter is the regression test for the widening
// bug: batchQuery used to mirror only a subset of the search params, so a
// selector built under a filter it did not know about silently matched more
// files than the user had selected. For a location that means writing
// coordinates permanently into files that were never on screen.
//
// date_from stands in for the whole dropped set (kind, bbox, durations,
// libraries): it was absent from the old struct, so before the fix this test
// would edit both files instead of one.
func TestBatchSelectorHonoursEveryFilter(t *testing.T) {
	h, s, _, files := geoServer(t, "old.jpg", "new.jpg")
	ctx := context.Background()

	// Two photos, two capture dates. The user filters to the later one.
	for name, date := range map[string]string{"old.jpg": "2019-05-01", "new.jpg": "2024-08-01"} {
		f := files[name]
		if err := s.ApplyPatches(ctx, []db.Patch{{ID: f.ID, Set: map[string]any{"date": date}}}); err != nil {
			t.Fatal(err)
		}
	}

	body := map[string]any{
		"selector": map[string]any{"query": map[string]any{
			"library":   "photos",
			"date_from": "2024-01-01",
		}},
		"patch": map[string]any{"gps": geoTxt},
	}
	w := postJSON(t, h, "/api/files/batch", "secret", body)
	if w.Code != http.StatusOK {
		t.Fatalf("batch: code %d: %s", w.Code, w.Body)
	}
	var res batchResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Updated != 1 {
		t.Errorf("updated=%d, want 1 — the date filter was dropped and the selection widened", res.Updated)
	}
	if _, _, ok := storedCoords(t, s, files["new.jpg"].ID); !ok {
		t.Error("new.jpg (in the filter) was not edited")
	}
	if _, _, ok := storedCoords(t, s, files["old.jpg"].ID); ok {
		t.Error("old.jpg was outside the date filter and must not have been touched")
	}
}

// A selector that names two mutually exclusive scopes is a bad request, not a
// silently-intersected third question. This only reaches the caller now that
// the selector shares /api/search's parser.
func TestBatchSelectorRejectsContradictoryScope(t *testing.T) {
	h, _, _, _ := geoServer(t, "a.jpg")
	body := map[string]any{
		"selector": map[string]any{"query": map[string]any{
			"library":   "photos",
			"libraries": "photos,other",
		}},
		"patch": map[string]any{"rating": 3},
	}
	if w := postJSON(t, h, "/api/files/batch", "secret", body); w.Code != http.StatusBadRequest {
		t.Errorf("code %d, want 400", w.Code)
	}
}
