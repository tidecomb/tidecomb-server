package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNameZipMembers(t *testing.T) {
	members := func(paths ...string) []zipMember {
		out := make([]zipMember, len(paths))
		for i, p := range paths {
			out[i] = zipMember{rel: p}
		}
		return out
	}
	names := func(m []zipMember) []string {
		out := make([]string, len(m))
		for i := range m {
			out[i] = m[i].name
		}
		return out
	}

	m := members("a/one.mp4", "b/ONE.mp4", "c/one.mp4", `d/x:y\z.jpg`, "..")
	nameZipMembers(m)
	want := []string{"one.mp4", "ONE (2).mp4", "one (3).mp4", "x_y_z.jpg", "file"}
	if got := names(m); !slices.Equal(got, want) {
		t.Errorf("names = %q, want %q", got, want)
	}
}

func TestDownload(t *testing.T) {
	srv, h, media, _ := newTestServer(t)
	ids := clipsFileIDs(t, h)
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	createUser(t, h, `{"username":"stranger","password":"passphrase1"}`)
	owner := login(t, h, "owner", "passphrase1")
	stranger := login(t, h, "stranger", "passphrase1")

	// Every download is a form post naming the files it wants.
	post := func(c *http.Cookie, path, selector string) *httptest.ResponseRecorder {
		t.Helper()
		form := url.Values{"selector": {selector}}
		req := httptest.NewRequest("POST", "/api/files/download"+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(c)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	both := `{"ids":["` + ids[0] + `","` + ids[1] + `"]}`
	summary := func() zipSummary {
		t.Helper()
		w := post(owner, "/summary", both)
		if w.Code != http.StatusOK {
			t.Fatalf("summary: %d %s", w.Code, w.Body)
		}
		var sum zipSummary
		if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
			t.Fatal(err)
		}
		return sum
	}
	entries := func(w *httptest.ResponseRecorder) (n int, bytes_ int64) {
		t.Helper()
		zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range zr.File {
			if f.Method != zip.Store {
				t.Errorf("%s: compressed", f.Name)
			}
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			c, err := io.Copy(io.Discard, rc) // verifies the CRC
			rc.Close()
			if err != nil {
				t.Fatalf("%s: %v", f.Name, err)
			}
			bytes_ += c
		}
		return len(zr.File), bytes_
	}

	// The fixture indexes b.mp4 without creating it: reported, not fatal.
	if got := summary(); got.Files != 1 || !slices.Equal(got.Skipped, []string{"b.mp4"}) {
		t.Fatalf("with a missing file: summary = %+v", got)
	}
	// media is <library>/CC/Album/5/a.mp4; b.mp4 belongs at <library>/AA.
	lib := filepath.Join(filepath.Dir(media), "..", "..", "..")
	if err := os.MkdirAll(filepath.Join(lib, "AA"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib, "AA", "b.mp4"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := summary()
	if sum.Files != 2 || sum.TooLarge || len(sum.Skipped) != 0 || sum.MaxSize != defaultZipMax {
		t.Fatalf("summary = %+v", sum)
	}

	w := post(owner, "", both)
	if w.Code != http.StatusOK {
		t.Fatalf("download: %d %s", w.Code, w.Body)
	}
	if n, total := entries(w); n != 2 || total != sum.TotalSize {
		t.Errorf("zip has %d entries, %d bytes; summary said %+v", n, total, sum)
	}

	// One file; an id that names nothing adds nothing.
	w = post(owner, "", `{"ids":["`+ids[1]+`","0123456789abcdef01234567"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("one file: %d %s", w.Code, w.Body)
	}
	if n, _ := entries(w); n != 1 {
		t.Errorf("one file: %d entries, want 1", n)
	}

	// A query selects everything it matches, as the bulk actions do.
	if w := post(owner, "/summary", `{"query":{}}`); w.Code != http.StatusOK {
		t.Errorf("query selector: %d %s", w.Code, w.Body)
	}

	for name, sel := range map[string]string{"empty": `{}`, "not JSON": `nope`, "both": `{"ids":["x"],"query":{}}`} {
		if w := post(owner, "", sel); w.Code != http.StatusBadRequest {
			t.Errorf("%s selector: %d, want 400", name, w.Code)
		}
	}

	// Someone who cannot read the library gets nothing of it.
	if w := post(stranger, "", both); w.Code == http.StatusOK {
		t.Errorf("stranger download: got 200")
	}
	var strange zipSummary
	if w := post(stranger, "/summary", both); w.Code == http.StatusOK {
		_ = json.Unmarshal(w.Body.Bytes(), &strange)
		if strange.Files != 0 {
			t.Errorf("stranger summary: %+v", strange)
		}
	}

	// The old routes are gone, and a GET never was one.
	for _, p := range []string{"/api/files/download", "/api/collections/x/download", "/api/collections/x/download/summary"} {
		if w := jsonReq(t, h, "GET", p, "", owner); w.Code == http.StatusOK {
			t.Errorf("GET %s: got 200", p)
		}
	}

	srv.zipMax = sum.TotalSize - 1
	if got := summary(); !got.TooLarge {
		t.Errorf("over the cap: summary = %+v", got)
	}
	if w := post(owner, "", both); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("over the cap: %d, want 413", w.Code)
	}
}
