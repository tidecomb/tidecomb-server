package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/staging"
)

func TestParseContentRange(t *testing.T) {
	start, end, total, err := parseContentRange("bytes 0-1048575/41943040")
	if err != nil || start != 0 || end != 1048575 || total != 41943040 {
		t.Fatalf("got %d-%d/%d, %v", start, end, total, err)
	}
}

// The unsized forms the header permits cannot be checked for
// completeness, so they are refused rather than half-supported.
func TestParseContentRangeRejectsMalformedAndUnsized(t *testing.T) {
	for _, header := range []string{
		"", "0-10/100", "bytes 0-10", "bytes */100", "bytes 0-10/*",
		"bytes 10-5/100", "bytes -1-10/100", "bytes 0-100/100", "bytes a-b/c",
		"bytes 0-10/0",
	} {
		if _, _, _, err := parseContentRange(header); err == nil {
			t.Errorf("parseContentRange(%q) accepted it", header)
		}
	}
}

// createUpload opens a session and returns it.
func createUpload(t *testing.T, h http.Handler, filename string, size int64) db.UploadSession {
	t.Helper()
	w := postJSON(t, h, "/api/libraries/clips/uploads", "secret",
		uploadCreateReq{Filename: filename, Size: size})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: got %d: %s", w.Code, w.Body.String())
	}
	var session db.UploadSession
	if err := json.Unmarshal(w.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	return session
}

func appendChunk(t *testing.T, h http.Handler, id string, start int64, chunk []byte, total int64) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("PATCH", "/api/uploads/"+id, bytes.NewReader(chunk))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Range",
		fmt.Sprintf("bytes %d-%d/%d", start, start+int64(len(chunk))-1, total))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestUploadAppendsChunksInOrder(t *testing.T) {
	srv, h, media, _ := newTestServer(t)
	libPath := srv.mustLibPath(t, "clips")
	_ = media

	payload := bytes.Repeat([]byte("abcdefgh"), 4) // 32 bytes
	session := createUpload(t, h, "IMG_0001.mp4", int64(len(payload)))

	if w := appendChunk(t, h, session.ID, 0, payload[:16], 32); w.Code != http.StatusNoContent {
		t.Fatalf("first chunk: got %d: %s", w.Code, w.Body.String())
	} else if got := w.Header().Get("Upload-Offset"); got != "16" {
		t.Fatalf("Upload-Offset = %q, want 16", got)
	}
	if w := appendChunk(t, h, session.ID, 16, payload[16:], 32); w.Code != http.StatusNoContent {
		t.Fatalf("second chunk: got %d: %s", w.Code, w.Body.String())
	}

	staged := staging.Path(libPath, session.ID, ".mp4")
	got, err := os.ReadFile(staged)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("staged bytes differ: got %d bytes, want %d", len(got), len(payload))
	}
}

// A client that guesses at the offset is how a file ends up with a hole
// that every header-level check reports as healthy.
func TestUploadRejectsWrongOffsetAndReportsTheTruth(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	session := createUpload(t, h, "clip.mp4", 100)
	if w := appendChunk(t, h, session.ID, 0, make([]byte, 10), 100); w.Code != http.StatusNoContent {
		t.Fatalf("first chunk: got %d", w.Code)
	}
	w := appendChunk(t, h, session.ID, 50, make([]byte, 10), 100)
	if w.Code != http.StatusConflict {
		t.Fatalf("got %d, want 409", w.Code)
	}
	if got := w.Header().Get("Upload-Offset"); got != "10" {
		t.Errorf("Upload-Offset = %q, want the server's true offset 10", got)
	}
}

func TestUploadRejectsMismatchedTotal(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	session := createUpload(t, h, "clip.mp4", 100)
	if w := appendChunk(t, h, session.ID, 0, make([]byte, 10), 999); w.Code != http.StatusConflict {
		t.Fatalf("got %d, want 409", w.Code)
	}
}

func TestUploadRejectsChunkPastDeclaredSize(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	session := createUpload(t, h, "clip.mp4", 10)
	req := httptest.NewRequest("PATCH", "/api/uploads/"+session.ID, bytes.NewReader(make([]byte, 50)))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Range", "bytes 0-49/10")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	// The declared total disagrees with the session, which is caught first.
	if w.Code != http.StatusConflict && w.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want a refusal", w.Code)
	}
}

// The extension is the only part of a client filename that reaches the
// disk, and scan.KindForExt needs it.
func TestUploadRequiresAUsableExtension(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	for _, name := range []string{"noextension", "../../etc/passwd", "weird.<script>", ""} {
		w := postJSON(t, h, "/api/libraries/clips/uploads", "secret",
			uploadCreateReq{Filename: name, Size: 10})
		if w.Code != http.StatusBadRequest {
			t.Errorf("filename %q: got %d, want 400", name, w.Code)
		}
	}
}

func TestUploadRequiresPositiveSize(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	w := postJSON(t, h, "/api/libraries/clips/uploads", "secret",
		uploadCreateReq{Filename: "a.mp4", Size: 0})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", w.Code)
	}
}

func TestUploadStatusIsTheResumeProbe(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	session := createUpload(t, h, "clip.mp4", 100)
	appendChunk(t, h, session.ID, 0, make([]byte, 40), 100)

	w := request(t, h, "GET", "/api/uploads/"+session.ID, "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("got %d", w.Code)
	}
	if got := w.Header().Get("Upload-Offset"); got != "40" {
		t.Errorf("Upload-Offset = %q, want 40", got)
	}
	var got db.UploadSession
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Received != 40 || got.Size != 100 {
		t.Errorf("session reports %d/%d, want 40/100", got.Received, got.Size)
	}
}

func TestUploadAbandonRemovesRowAndBytes(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	libPath := srv.mustLibPath(t, "clips")
	session := createUpload(t, h, "clip.mp4", 100)
	appendChunk(t, h, session.ID, 0, make([]byte, 40), 100)
	staged := staging.Path(libPath, session.ID, ".mp4")
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("staged file missing before abandon: %v", err)
	}

	w := request(t, h, "DELETE", "/api/uploads/"+session.ID, "secret")
	if w.Code != http.StatusNoContent {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Error("staged bytes survived abandon")
	}
	if w := request(t, h, "GET", "/api/uploads/"+session.ID, "secret"); w.Code != http.StatusNotFound {
		t.Errorf("session survived abandon: got %d", w.Code)
	}
}

func TestUploadUnknownSessionIs404(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	if w := request(t, h, "GET", "/api/uploads/nope", "secret"); w.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", w.Code)
	}
}

func TestUploadRequiresAuth(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	w := postJSON(t, h, "/api/libraries/clips/uploads", "",
		uploadCreateReq{Filename: "a.mp4", Size: 10})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", w.Code)
	}
}

func TestUploadUnknownLibraryIs404(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	w := postJSON(t, h, "/api/libraries/nope/uploads", "secret",
		uploadCreateReq{Filename: "a.mp4", Size: 10})
	if w.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", w.Code)
	}
}

// files.upload is advertised now that a session can be committed. The
// capability and the commit route have to move together in both
// directions: advertising it without a commit walks a client into a dead
// end, and withholding it with one hides a path that works.
func TestUploadCapabilityAdvertised(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	w := request(t, h, "GET", "/api/version", "secret")
	var info versionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	for _, c := range info.Capabilities {
		if c == "files.upload" {
			return
		}
	}
	t.Fatal("files.upload not advertised, but POST /api/uploads/{uid}/complete exists")
}

// A client feature-detects device tokens before offering background
// backup, so the capability and the route move together.
func TestDeviceTokenCapabilityAdvertised(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	w := request(t, h, "GET", "/api/version", "secret")
	var info versionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	for _, c := range info.Capabilities {
		if c == "auth.device_tokens" {
			return
		}
	}
	t.Fatal("auth.device_tokens not advertised, but POST /api/device-tokens exists")
}

// mustLibPath resolves a library's base path for assertions about staged
// files.
func (s *Server) mustLibPath(t *testing.T, id string) string {
	t.Helper()
	lib, err := s.library(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return lib.Path
}
