package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/search"
)

func TestNameZipMembers(t *testing.T) {
	members := func(paths ...string) []zipMember {
		out := make([]zipMember, len(paths))
		for i, p := range paths {
			out[i] = zipMember{rec: search.Result{}}
			out[i].rec.Path = p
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
	nameZipMembers(m, false)
	want := []string{"one.mp4", "ONE (2).mp4", "one (3).mp4", "x_y_z.jpg", "file"}
	if got := names(m); !slices.Equal(got, want) {
		t.Errorf("names = %q, want %q", got, want)
	}

	m = members("a/b.mp4", "a/a.mp4")
	nameZipMembers(m, true)
	want = []string{"001 - b.mp4", "002 - a.mp4"}
	if got := names(m); !slices.Equal(got, want) {
		t.Errorf("ordered names = %q, want %q", got, want)
	}
}

func TestCollectionDownload(t *testing.T) {
	srv, h, media, _ := newTestServer(t)
	ids := clipsFileIDs(t, h)
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	createUser(t, h, `{"username":"stranger","password":"passphrase1"}`)
	owner := login(t, h, "owner", "passphrase1")
	stranger := login(t, h, "stranger", "passphrase1")
	coll := createColl(t, h, owner, `{"name":"Road Trip","type":"video"}`)
	base := "/api/collections/" + coll

	summary := func() collectionZipSummary {
		t.Helper()
		w := jsonReq(t, h, "GET", base+"/download/summary", "", owner)
		if w.Code != http.StatusOK {
			t.Fatalf("summary: %d %s", w.Code, w.Body)
		}
		var sum collectionZipSummary
		if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
			t.Fatal(err)
		}
		return sum
	}

	if w := jsonReq(t, h, "GET", base+"/download", "", owner); w.Code != http.StatusConflict {
		t.Errorf("empty collection: %d, want 409", w.Code)
	}

	if w := jsonReq(t, h, "POST", base+"/items",
		`{"file_ids":["`+ids[0]+`","`+ids[1]+`"]}`, owner); w.Code != http.StatusOK {
		t.Fatalf("add items: %d %s", w.Code, w.Body)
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
	if sum.Files != 2 || sum.TooLarge || len(sum.Skipped) != 0 || sum.MaxSize != defaultCollectionZipMax {
		t.Fatalf("summary = %+v", sum)
	}

	w := jsonReq(t, h, "GET", base+"/download", "", owner)
	if w.Code != http.StatusOK {
		t.Fatalf("download: %d %s", w.Code, w.Body)
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, f := range zr.File {
		if f.Method != zip.Store {
			t.Errorf("%s: compressed", f.Name)
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, rc) // verifies the CRC
		rc.Close()
		if err != nil {
			t.Fatalf("%s: %v", f.Name, err)
		}
		total += n
	}
	if len(zr.File) != 2 || total != sum.TotalSize {
		t.Errorf("zip has %d entries, %d bytes; summary said %+v", len(zr.File), total, sum)
	}

	// A selection: only those members, and an id outside the collection adds
	// nothing.
	post := func(path, form string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", base+path, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(owner)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	w = post("/download", "ids="+ids[1]+",0123456789abcdef01234567")
	if w.Code != http.StatusOK {
		t.Fatalf("selected download: %d %s", w.Code, w.Body)
	}
	zr, err = zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 1 {
		t.Errorf("selected download: %d entries, want 1", len(zr.File))
	}
	if w := post("/download/summary", "ids="+ids[1]); !strings.Contains(w.Body.String(), `"files":1`) {
		t.Errorf("selected summary: %d %s", w.Code, w.Body)
	}
	if w := post("/download", "ids="); w.Code != http.StatusBadRequest {
		t.Errorf("empty selection: %d, want 400", w.Code)
	}

	for _, p := range []string{"/download", "/download/summary"} {
		if w := jsonReq(t, h, "GET", base+p, "", stranger); w.Code == http.StatusOK {
			t.Errorf("stranger %s: got 200", p)
		}
	}

	srv.collectionZipMax = sum.TotalSize - 1
	if got := summary(); !got.TooLarge {
		t.Errorf("over the cap: summary = %+v", got)
	}
	if w := jsonReq(t, h, "GET", base+"/download", "", owner); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("over the cap: %d, want 413", w.Code)
	}
}
