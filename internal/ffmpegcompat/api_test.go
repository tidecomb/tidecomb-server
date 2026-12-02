package ffmpegcompat

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/server"
)

// api is a real server, handlers and all, over a temporary library: what the
// dashboard and the native clients talk to. Going through it tests the code the
// server runs, not a copy of its ffmpeg arguments.
type api struct {
	t         *testing.T
	h         http.Handler
	store     *db.Store
	lib       config.Library
	thumbs    string
	idsByPath map[string]string
}

const apiToken = "secret"

// newAPI makes a library of the given type, lets fill put files in it, scans it,
// and starts the server over it.
func newAPI(t *testing.T, lib config.Library, fill func(dir string)) *api {
	t.Helper()
	ctx := context.Background()
	store := mtest.Store(t)
	lib.ID, lib.Name, lib.Path = "media", "media", t.TempDir()
	if lib.Type == "" {
		lib.Type = config.MediaTypeVideo
	}
	if err := store.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	fill(lib.Path)
	if _, err := scan.Scan(ctx, store, lib); err != nil {
		t.Fatal(err)
	}
	// Duration, codecs and the rest come from the metadata pass, as in a real library.
	if _, err := scan.RefreshMetadata(ctx, store, lib, scan.MetaOptions{}); err != nil {
		t.Fatal(err)
	}
	files, err := store.SearchFiles(ctx, "", nil, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, f := range files {
		ids[f.Path] = f.ID
	}
	thumbs := t.TempDir()
	h, closer := server.New(server.Options{Store: store, Token: apiToken, ThumbDir: thumbs,
		Maintenance: server.MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return &api{t: t, h: h, store: store, lib: lib, thumbs: thumbs, idsByPath: ids}
}

// get returns the status, content type and body of an authenticated GET. A 503
// is the server saying it is busy (renders are limited to what the machine can
// do at once, so a small container serves a few at a time), never that it is
// broken, and the clients try again after the Retry-After it names: so does
// this, for up to a minute, before giving the 503 back.
func (a *api) get(path string) (int, string, []byte) {
	a.t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+apiToken)
		rec := httptest.NewRecorder()
		a.h.ServeHTTP(rec, req)
		if rec.Code == http.StatusServiceUnavailable && time.Now().Before(deadline) {
			wait := time.Second
			if n, err := strconv.Atoi(rec.Header().Get("Retry-After")); err == nil && n >= 0 && n < 5 {
				wait = time.Duration(n) * time.Second
			}
			time.Sleep(max(wait, 100*time.Millisecond))
			continue
		}
		body, _ := io.ReadAll(rec.Result().Body)
		return rec.Code, rec.Header().Get("Content-Type"), body
	}
}

// send makes an authenticated request with an optional JSON body.
func (a *api) send(method, path string, body any) (int, []byte) {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			a.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Authorization", "Bearer "+apiToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	out, _ := io.ReadAll(rec.Result().Body)
	return rec.Code, out
}

// id is the record id of a file by its path in the library.
func (a *api) id(rel string) string {
	a.t.Helper()
	id, ok := a.idsByPath[rel]
	if !ok {
		a.t.Fatalf("%s is not in the index", rel)
	}
	return id
}

// writeTemp writes body into dir and returns the path.
func writeTemp(dir, name string, body []byte) string {
	p := filepath.Join(dir, name)
	os.WriteFile(p, body, 0o644)
	return p
}

var _ = strconv.Itoa
