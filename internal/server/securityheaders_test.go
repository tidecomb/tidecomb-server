package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// TestSecurityHeaders: every response carries the three generic headers;
// only the dashboard document carries the page CSP, never an asset, an API
// answer or media bytes (TC-0182 finding 10).
func TestSecurityHeaders(t *testing.T) {
	srv, h, _, fileID := newTestServer(t)
	srv.static = fstest.MapFS{
		"index.html":    {Data: []byte("<!doctype html><title>t</title>")},
		"assets/app.js": {Data: []byte("console.log(1)")},
	}

	get := func(path, token string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK && w.Code != http.StatusPartialContent {
			t.Fatalf("GET %s = %d: %s", path, w.Code, w.Body)
		}
		return w
	}
	generic := func(name string, w *httptest.ResponseRecorder) {
		t.Helper()
		for k, want := range map[string]string{
			"X-Content-Type-Options": "nosniff",
			"Referrer-Policy":        "same-origin",
			"X-Frame-Options":        "DENY",
		} {
			if got := w.Header().Get(k); got != want {
				t.Errorf("%s: %s = %q, want %q", name, k, got, want)
			}
		}
	}

	for _, path := range []string{"/", "/some/client/route"} {
		w := get(path, "")
		generic(path, w)
		csp := w.Header().Get("Content-Security-Policy")
		if csp == "" {
			t.Errorf("%s: no page CSP on the dashboard document", path)
		}
		for _, must := range []string{"default-src 'self'", "frame-ancestors 'none'", "object-src 'none'"} {
			if !strings.Contains(csp, must) {
				t.Errorf("%s: CSP lacks %q: %s", path, must, csp)
			}
		}
		// Artwork lookup's candidate covers load from the catalogs.
		img := "img-src 'self' https://*.mzstatic.com https://coverartarchive.org https://archive.org https://*.archive.org;"
		if !strings.Contains(csp, img) {
			t.Errorf("%s: CSP lacks %q: %s", path, img, csp)
		}
		if strings.Contains(csp, "unsafe-") {
			t.Errorf("%s: CSP allows unsafe-*: %s", path, csp)
		}
		if w.Header().Get("Content-Security-Policy-Report-Only") != "" {
			t.Errorf("%s: a Report-Only copy sent alongside the enforced policy", path)
		}
	}

	for name, w := range map[string]*httptest.ResponseRecorder{
		"asset":        get("/assets/app.js", ""),
		"api":          get("/api/libraries", "secret"),
		"media stream": get("/api/files/"+fileID+"/stream", "secret"),
	} {
		generic(name, w)
		if v := w.Header().Get("Content-Security-Policy-Report-Only") + w.Header().Get("Content-Security-Policy"); v != "" {
			t.Errorf("%s: carries the page CSP: %s", name, v)
		}
	}
}
