package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// mixedServer builds a server holding one "mixed" library with a photo and
// a video in it, and returns the two file ids. It is the shape the
// kind-gating tests need: one library whose files are not all one kind.
func mixedServer(t *testing.T) (http.Handler, string, string) {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()

	libPath := t.TempDir()
	for _, name := range []string{"IMG_1.jpg", "IMG_2.mp4"} {
		if err := os.WriteFile(filepath.Join(libPath, name), []byte("0123456789abcdef"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lib := config.Library{ID: "roll", Name: "Roll", Path: libPath, Type: config.MediaTypeMixed}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}

	photo := db.File{ID: db.NewID(), Library: "roll", Path: "IMG_1.jpg",
		Type: "photo", Size: 16, Mtime: 1, LastSeen: 1, Title: "Still"}
	video := db.File{ID: db.NewID(), Library: "roll", Path: "IMG_2.mp4",
		Type: "video", Size: 16, Mtime: 1, LastSeen: 1, Title: "Clip"}
	for _, f := range []db.File{photo, video} {
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	// Maintenance off: a test must not acquire a background ticker that
	// could fire a real scan underneath it.
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return h, photo.ID, video.ID
}

func send(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// Editability follows the file, not the library: both a photo and a video
// in the same mixed library get past the kind gate, each routed to its own
// writer. Neither may still succeed here (the fixture files are stub bytes,
// and kid3-cli/exiftool may be absent), so these assert only that nothing
// is rejected for being the wrong kind.
func TestMixedLibraryEditGatesOnFileKind(t *testing.T) {
	h, photoID, videoID := mixedServer(t)

	for _, tc := range []struct{ name, id string }{
		{"photo", photoID},
		{"video", videoID},
	} {
		w := send(t, h, "PATCH", "/api/files/"+tc.id, `{"title":"ok"}`)
		if strings.Contains(w.Body.String(), "not supported for this file type") {
			t.Errorf("%s rejected as a non-editable kind: %s", tc.name, w.Body)
		}
	}
}

// A photo accepts only the fields it can round-trip. Fields that live in
// MP4 ilst atoms are rejected outright rather than silently dropped, so a
// caller is never told an edit succeeded that the next rescan would undo.
func TestPhotoEditRejectsVideoOnlyFields(t *testing.T) {
	h, photoID, _ := mixedServer(t)

	w := send(t, h, "PATCH", "/api/files/"+photoID, `{"genre":"Rock","artist":"X"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("video-only fields on a photo: got %d, want 400 (body %s)", w.Code, w.Body)
	}
	for _, want := range []string{"genre", "artist"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("reason does not name %q: %s", want, w.Body)
		}
	}

	// EXIF has no bare-year form, so an unparseable date is a bad request
	// rather than a write failure.
	w = send(t, h, "PATCH", "/api/files/"+photoID, `{"date":"2021"}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("bare-year date on a photo: got %d, want 400 (body %s)", w.Code, w.Body)
	}
}

// A bulk edit over a mixed selection applies each field where it can:
// a photo carries no genre, so it is skipped with a reason rather than
// counted as updated or failed. Reporting it matters — silently counting
// it would tell the user the photos were edited when nothing was written.
func TestBulkEditSkipsPhotosWithNoApplicableFields(t *testing.T) {
	h, photoID, videoID := mixedServer(t)

	body := `{"selector":{"ids":["` + photoID + `","` + videoID + `"]},"patch":{"genre":"Rock"}}`
	w := send(t, h, "POST", "/api/files/batch", body)
	if w.Code != http.StatusOK {
		t.Fatalf("batch update: got %d (body %s)", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "nothing in this edit applies to a photo") {
		t.Errorf("photo not skipped with a reason: %s", w.Body)
	}
	// The photo must not be reported as updated: nothing was written to it.
	if strings.Contains(w.Body.String(), `"updated":2`) {
		t.Errorf("photo counted as updated for a genre-only patch: %s", w.Body)
	}
}

// The batch summary reports the selection's composition so the UI can
// offer only the fields that apply to it.
func TestBatchSummaryReportsKinds(t *testing.T) {
	h, photoID, videoID := mixedServer(t)

	body := `{"selector":{"ids":["` + photoID + `","` + videoID + `"]}}`
	w := send(t, h, "POST", "/api/files/batch/summary", body)
	if w.Code != http.StatusOK {
		t.Fatalf("batch summary: got %d (body %s)", w.Code, w.Body)
	}
	for _, want := range []string{`"photo":1`, `"video":1`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("summary missing %s: %s", want, w.Body)
		}
	}
}

// Chapters are video-only, again per file rather than per library.
func TestMixedLibraryChaptersGateOnFileKind(t *testing.T) {
	h, photoID, videoID := mixedServer(t)

	w := send(t, h, "PUT", "/api/files/"+photoID+"/chapters", `{"chapters":[]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("chapters on a photo: got %d, want 400 (body %s)", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "video files only") {
		t.Errorf("unexpected reason: %s", w.Body)
	}

	w = send(t, h, "PUT", "/api/files/"+videoID+"/chapters", `{"chapters":[]}`)
	if strings.Contains(w.Body.String(), "video files only") {
		t.Errorf("video rejected as a non-video kind: %s", w.Body)
	}
}

// A clip shorter than the configured thumbnail offset has no frame at the
// seek offset, which is ordinary for phone-shot video. The renderer falls
// back to frame 0 instead of failing.
func TestThumbFallsBackToFirstFrame(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "short.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=15:duration=1",
		"-c:v", "libx264", "-y", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}

	// t is well past the 1-second clip, as the 5s default would be.
	cache := filepath.Join(dir, "thumb.jpg")
	if err := generateImage(src, cache, 30, 320, nil); err != nil {
		t.Fatalf("thumbnail for a short clip failed: %v", err)
	}
	info, err := os.Stat(cache)
	if err != nil || info.Size() == 0 {
		t.Fatalf("expected a non-empty thumbnail: %v", err)
	}
}

// The ?kind= filter splits a mixed library's files by their own kind.
func TestSearchKindFilter(t *testing.T) {
	h, _, _ := mixedServer(t)

	for _, tc := range []struct{ query, want string }{
		{"kind=photo", "IMG_1.jpg"},
		{"kind=video", "IMG_2.mp4"},
	} {
		w := request(t, h, "GET", "/api/search?library=roll&"+tc.query, "secret")
		if w.Code != http.StatusOK {
			t.Fatalf("%s: got %d", tc.query, w.Code)
		}
		body := w.Body.String()
		if !strings.Contains(body, tc.want) {
			t.Errorf("%s: missing %s in %s", tc.query, tc.want, body)
		}
		if strings.Count(body, `"path"`) != 1 {
			t.Errorf("%s: expected exactly one result, got %s", tc.query, body)
		}
	}

	// Both kinds are present without the filter.
	w := request(t, h, "GET", "/api/search?library=roll", "secret")
	if n := strings.Count(w.Body.String(), `"path"`); n != 2 {
		t.Errorf("unfiltered search returned %d results, want 2", n)
	}

	// An unknown kind is a client error, not a silent empty result.
	if w := request(t, h, "GET", "/api/search?library=roll&kind=mixed", "secret"); w.Code != http.StatusBadRequest {
		t.Errorf("kind=mixed: got %d, want 400", w.Code)
	}
}
