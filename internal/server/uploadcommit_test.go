package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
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
	"github.com/tidecomb/tidecomb-server/internal/staging"
)

// datedPhoto is a JPEG with a title and a January 2026 capture date. It has to
// be a real picture with EXIF, because the point of the commit step is that the
// destination comes out of the file itself: a byte string would place every
// upload in the inbox and prove nothing.
func datedPhoto(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{230, 140, 60, 255}), image.Point{}, draw.Src)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "dated.jpg")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("exiftool", "-q", "-overwrite_original", "-Title=Beach sunset",
		"-DateTimeOriginal=2026:01:15 18:30:00", path).CombinedOutput()
	if err != nil {
		t.Fatalf("exiftool: %v: %s", err, out)
	}
	return mustRead(t, path)
}

// uploadServer seeds a photo library using the product's own default photo
// structure, so the test exercises the layout real users get.
func uploadServer(t *testing.T) (http.Handler, *db.Store, string) {
	t.Helper()
	if _, err := exec.LookPath("exiftool"); err != nil {
		t.Skip("exiftool not available")
	}
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()
	lib := config.Library{
		ID: "photos", Name: "Photos", Path: libPath,
		Type:      config.MediaTypePhoto,
		Structure: config.DefaultStructure(config.MediaTypePhoto),
	}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return h, s, libPath
}

// upload runs a whole session: create, one chunk, commit.
func upload(t *testing.T, h http.Handler, name string, payload []byte, destDir string) *httptest.ResponseRecorder {
	t.Helper()
	req := uploadCreateReq{Filename: name, Size: int64(len(payload)), DestDir: destDir}
	w := postJSON(t, h, "/api/libraries/photos/uploads", "secret", req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var session db.UploadSession
	if err := json.Unmarshal(w.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	pr := httptest.NewRequest("PATCH", "/api/uploads/"+session.ID, bytes.NewReader(payload))
	pr.Header.Set("Authorization", "Bearer secret")
	pr.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
	pw := httptest.NewRecorder()
	h.ServeHTTP(pw, pr)
	if pw.Code != http.StatusNoContent {
		t.Fatalf("append: %d %s", pw.Code, pw.Body)
	}
	return postJSON(t, h, "/api/uploads/"+session.ID+"/complete", "secret", nil)
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("fixture %s: %v", p, err)
	}
	return b
}

// The headline case: a dated photo is filed by the library's template, is
// indexed without any scan, and is not left pending for the next one.
func TestUploadCommitPlacesByTemplate(t *testing.T) {
	h, s, libPath := uploadServer(t)
	ctx := context.Background()
	payload := datedPhoto(t)

	w := upload(t, h, "beach-sunset.jpg", payload, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("commit: %d %s", w.Code, w.Body)
	}
	const want = "2026/01/beach-sunset.jpg"
	if _, err := os.Stat(filepath.Join(libPath, filepath.FromSlash(want))); err != nil {
		t.Fatalf("expected the file at %s: %v", want, err)
	}
	// Nothing is left in staging.
	if entries, err := os.ReadDir(staging.Root(libPath)); err == nil && len(entries) > 0 {
		t.Errorf("staging still holds %d entries", len(entries))
	}

	// Indexed immediately, with no scan having run.
	id, ok, err := s.FileIDByPath(ctx, "photos", want)
	if err != nil || !ok {
		t.Fatalf("FileIDByPath(%s) = %v, %v", want, ok, err)
	}
	// And the extraction witness is stamped, so the next scan does not
	// re-run exiftool over everything that was just uploaded.
	pending, err := s.PendingFiles(ctx, "photos", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pending {
		if p.ID == id {
			t.Error("a just-committed file is pending extraction; the witness was not stamped")
		}
	}
}

// Several fields have no in-file source and fall back to the path: a
// photo's album is its parent directory, an untagged track's title is its
// filename. Extraction happens while the bytes are still in .tc-staging
// under a session id, so without care those record ".tc-staging" and a hex
// id — and they stick, because a photo is not re-extracted until its stat
// witness drifts.
//
// The record must say what a scan of the placed file would say.
func TestUploadCommitDoesNotLeakStagingIntoMetadata(t *testing.T) {
	h, s, _ := uploadServer(t)
	ctx := context.Background()
	if w := upload(t, h, "beach-sunset.jpg", datedPhoto(t), ""); w.Code != http.StatusCreated {
		t.Fatalf("commit: %d %s", w.Code, w.Body)
	}
	const placed = "2026/01/beach-sunset.jpg"
	id, ok, err := s.FileIDByPath(ctx, "photos", placed)
	if err != nil || !ok {
		t.Fatalf("FileIDByPath: %v %v", ok, err)
	}
	doc, err := s.GetFileDoc(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var f db.File
	if err := json.Unmarshal([]byte(doc), &f); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.Album, ".tc-staging") {
		t.Errorf("album = %q; the staging directory leaked into the record", f.Album)
	}
	// A photo's album is its parent directory and has no other source, so
	// it must be the one it landed in.
	if f.Album != "01" {
		t.Errorf("album = %q, want %q (the directory it was placed in)", f.Album, "01")
	}
	// The title comes from the file's own tags. A leaked session id would
	// be a bare 24-character hex string in its place.
	if f.Title == "" || isHexID(f.Title) {
		t.Errorf("title = %q; expected the file's own title, not a session id", f.Title)
	}
}

// isHexID reports whether s looks like one of the 24-hex-character record
// ids the server mints, which is what a path-derived title would leak.
func isHexID(s string) bool {
	if len(s) != 24 {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}

// The case the inbox exists for: same pipeline, no EXIF date, so the
// template cannot say where it goes.
func TestUploadCommitDivertsUndatedToInbox(t *testing.T) {
	h, _, libPath := uploadServer(t)

	stripped := filepath.Join(t.TempDir(), "no-exif.jpg")
	if err := os.WriteFile(stripped, datedPhoto(t), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("exiftool", "-all=", "-overwrite_original", stripped).CombinedOutput(); err != nil {
		t.Skipf("could not strip EXIF here: %v: %s", err, out)
	}

	w := upload(t, h, "no-exif.jpg", mustRead(t, stripped), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("commit: %d %s", w.Code, w.Body)
	}
	if got := w.Header().Get("X-Upload-Placement"); got != "inbox" {
		t.Errorf("X-Upload-Placement = %q, want inbox", got)
	}
	if _, err := os.Stat(filepath.Join(libPath, "Inbox", "no-exif.jpg")); err != nil {
		t.Fatalf("expected the file in the inbox: %v", err)
	}
}

// A caller that names a destination gets it, template or no template.
func TestUploadCommitHonoursDestDir(t *testing.T) {
	h, _, libPath := uploadServer(t)
	w := upload(t, h, "beach-sunset.jpg", datedPhoto(t), "Trips/Iceland")
	if w.Code != http.StatusCreated {
		t.Fatalf("commit: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(libPath, "Trips", "Iceland", "beach-sunset.jpg")); err != nil {
		t.Fatalf("expected the file under the chosen directory: %v", err)
	}
}

// A repeat backup re-sends what it already sent. That is success, not an
// error, and it must not produce a second copy.
func TestUploadCommitDedupes(t *testing.T) {
	h, _, libPath := uploadServer(t)
	payload := datedPhoto(t)
	if w := upload(t, h, "beach-sunset.jpg", payload, ""); w.Code != http.StatusCreated {
		t.Fatalf("first commit: %d %s", w.Code, w.Body)
	}
	w := upload(t, h, "beach-sunset.jpg", payload, "")
	if w.Code != http.StatusOK {
		t.Fatalf("second commit: %d %s, want 200", w.Code, w.Body)
	}
	var dup uploadDuplicateResp
	if err := json.Unmarshal(w.Body.Bytes(), &dup); err != nil {
		t.Fatal(err)
	}
	if dup.Status != "duplicate" {
		t.Errorf("status = %q, want duplicate", dup.Status)
	}
	if _, err := os.Stat(filepath.Join(libPath, "2026", "01", "beach-sunset (2).jpg")); err == nil {
		t.Error("dedupe let a second copy through")
	}
	if entries, err := os.ReadDir(staging.Root(libPath)); err == nil && len(entries) > 0 {
		t.Errorf("a deduped upload left %d staged files behind", len(entries))
	}
}

// Two different files that both want the same name: suffix, never clobber
// and never refuse. Two phones legitimately hold an IMG_0001.
func TestUploadCommitSuffixesOnCollision(t *testing.T) {
	h, _, libPath := uploadServer(t)
	payload := datedPhoto(t)
	if w := upload(t, h, "beach-sunset.jpg", payload, ""); w.Code != http.StatusCreated {
		t.Fatalf("first commit: %d %s", w.Code, w.Body)
	}
	// Same name, different bytes, so dedupe does not catch it.
	other := append(append([]byte{}, payload...), []byte("\n\n")...)
	if w := upload(t, h, "beach-sunset.jpg", other, ""); w.Code != http.StatusCreated {
		t.Fatalf("second commit: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(libPath, "2026", "01", "beach-sunset (2).jpg")); err != nil {
		t.Fatalf("expected a suffixed second file: %v", err)
	}
}

// The staged bytes must be what the session promised, in both length and
// content. A failed check keeps the session: the bytes are on disk and a
// client that can explain itself may retry.
func TestUploadCommitRefusesMismatchedBytes(t *testing.T) {
	h, s, _ := uploadServer(t)
	ctx := context.Background()
	payload := datedPhoto(t)

	// Declared size larger than what is sent: the session is never complete,
	// so the commit refuses on length.
	req := uploadCreateReq{Filename: "beach-sunset.jpg", Size: int64(len(payload)) + 10}
	w := postJSON(t, h, "/api/libraries/photos/uploads", "secret", req)
	var session db.UploadSession
	if err := json.Unmarshal(w.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	pr := httptest.NewRequest("PATCH", "/api/uploads/"+session.ID, bytes.NewReader(payload))
	pr.Header.Set("Authorization", "Bearer secret")
	pr.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)+10))
	pw := httptest.NewRecorder()
	h.ServeHTTP(pw, pr)
	if pw.Code != http.StatusNoContent {
		t.Fatalf("append: %d %s", pw.Code, pw.Body)
	}
	cw := postJSON(t, h, "/api/uploads/"+session.ID+"/complete", "secret", nil)
	if cw.Code != http.StatusConflict {
		t.Fatalf("commit of a short upload: %d %s, want 409", cw.Code, cw.Body)
	}
	if _, err := s.UploadSession(ctx, session.ID); err != nil {
		t.Errorf("a refused commit destroyed the session: %v", err)
	}
}

// A declared signature that does not match the bytes received is the one
// check that looks at content rather than counting it.
func TestUploadCommitRefusesWrongCsig(t *testing.T) {
	h, _, _ := uploadServer(t)
	payload := datedPhoto(t)
	req := uploadCreateReq{Filename: "beach-sunset.jpg", Size: int64(len(payload)),
		Csig: "00000000000000000000000000000000"}
	w := postJSON(t, h, "/api/libraries/photos/uploads", "secret", req)
	var session db.UploadSession
	if err := json.Unmarshal(w.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	pr := httptest.NewRequest("PATCH", "/api/uploads/"+session.ID, bytes.NewReader(payload))
	pr.Header.Set("Authorization", "Bearer secret")
	pr.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
	h.ServeHTTP(httptest.NewRecorder(), pr)

	cw := postJSON(t, h, "/api/uploads/"+session.ID+"/complete", "secret", nil)
	if cw.Code != http.StatusConflict {
		t.Fatalf("commit with a wrong csig: %d %s, want 409", cw.Code, cw.Body)
	}
}

// A file kind the library does not hold is refused before a single byte is
// accepted, not after four gigabytes have been sent.
func TestUploadCreateRejectsForeignKind(t *testing.T) {
	h, _, _ := uploadServer(t)
	w := postJSON(t, h, "/api/libraries/photos/uploads", "secret",
		uploadCreateReq{Filename: "song.m4a", Size: 10})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d %s, want 400", w.Code, w.Body)
	}
}

// A commit cannot land while a scan walk or a convert holds the library,
// and is admitted again the moment it lets go. The bytes are already
// staged and safe, so the answer to a busy library is "come back", never
// a lost upload.
func TestIngestGateExcludesCommitWhileHeld(t *testing.T) {
	gate := newIngestGate()
	ctx := context.Background()

	release := gate.exclusive("photos")
	if _, ok := gate.commit(ctx, "photos", 0); ok {
		t.Fatal("a commit was admitted while a scan held the library")
	}
	// A different library is unaffected: one library's scan must not stall
	// another's uploads.
	if done, ok := gate.commit(ctx, "clips", 0); !ok {
		t.Error("an unrelated library was blocked")
	} else {
		done()
	}
	release()

	done, ok := gate.commit(ctx, "photos", 0)
	if !ok {
		t.Fatal("a commit was refused after the scan released the library")
	}
	// Concurrent commits of different files are independent and both hold
	// it at once — only a scan or a convert excludes them.
	second, ok := gate.commit(ctx, "photos", 0)
	if !ok {
		t.Fatal("a second concurrent commit was refused")
	}
	second()
	done()
}
