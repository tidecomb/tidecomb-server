package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// paddedJSON builds a JSON body of about n bytes: a complete value followed by
// whitespace padding, so a handler that did get to decode it would see a
// perfectly valid request (and, for login, answer 401).
func paddedJSON(value string, n int) []byte {
	return append([]byte(value), bytes.Repeat([]byte(" "), n-len(value))...)
}

func assertJSONError(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["error"] == "" {
		t.Fatalf("want a JSON error body, got %q", w.Body.String())
	}
}

// A 2 MiB login is refused before the handler runs: had it reached the
// credential check, the valid JSON at the front would have produced 401.
func TestBodyLimitLoginOversizedIs413(t *testing.T) {
	h, _, _ := testServer(t)
	body := paddedJSON(`{"username":"nobody","password":"wrong"}`, 2<<20)
	req := httptest.NewRequest("POST", "/api/login", bytes.NewReader(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d, want 413: %s", w.Code, w.Body.String())
	}
	assertJSONError(t, w)
}

// A chunked body declares no length, so it cannot be refused up front; the
// reader stops at the limit and the decode fails. It must never get as far
// as a credential check.
func TestBodyLimitLoginChunkedOversizedIsRejected(t *testing.T) {
	h, _, _ := testServer(t)
	body := io.MultiReader(
		strings.NewReader(`{"username":"nobody","password":"`),
		strings.NewReader(strings.Repeat("x", 2<<20)),
		strings.NewReader(`"}`),
	)
	req := httptest.NewRequest("POST", "/api/login", body)
	if req.ContentLength != -1 {
		t.Fatalf("test setup: ContentLength = %d, want -1 (chunked)", req.ContentLength)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400: %s", w.Code, w.Body.String())
	}
}

// A small login is untouched by the limit.
func TestBodyLimitSmallLoginUnaffected(t *testing.T) {
	h, _, _ := testServer(t)
	w := postJSON(t, h, "/api/login", "", map[string]string{"username": "nobody", "password": "wrong"})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401: %s", w.Code, w.Body.String())
	}
}

// An upload chunk is exempt: one PATCH over the default limit still lands.
func TestBodyLimitUploadChunkExempt(t *testing.T) {
	h, _, _ := testServer(t)
	chunk := bytes.Repeat([]byte("z"), 2<<20)
	session := createUpload(t, h, "clip.mp4", int64(len(chunk)))
	w := appendChunk(t, h, session.ID, 0, chunk, int64(len(chunk)))
	if w.Code != http.StatusNoContent {
		t.Fatalf("got %d, want 204: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Upload-Offset"); got != strconv.Itoa(len(chunk)) {
		t.Fatalf("Upload-Offset = %q, want %d", got, len(chunk))
	}
}

// The collection import keeps its own 8 MiB: 2 MiB reaches the handler
// (which refuses an empty item list with 400), 9 MiB does not.
func TestBodyLimitCollectionImportKeeps8MiB(t *testing.T) {
	h, _, _ := testServer(t)
	post := func(n int) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/collections/import/match",
			bytes.NewReader(paddedJSON(`{"items":[]}`, n)))
		req.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if w := post(2 << 20); w.Code != http.StatusBadRequest {
		t.Fatalf("2 MiB: got %d, want the handler's 400: %s", w.Code, w.Body.String())
	}
	w := post(9 << 20)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("9 MiB: got %d, want 413: %s", w.Code, w.Body.String())
	}
	assertJSONError(t, w)
}
