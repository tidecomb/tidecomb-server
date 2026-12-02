package ffmpegcompat

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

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

// get returns the status, content type and body of an authenticated GET.
func (a *api) get(path string) (int, string, []byte) {
	a.t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	body, _ := io.ReadAll(rec.Result().Body)
	return rec.Code, rec.Header().Get("Content-Type"), body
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
