package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
)

// GET /api/libraries tells a client what to open each library sorted by, so the
// web dashboard and the native apps cannot disagree (TC-0142).
func TestLibrariesReportTheirEffectiveSort(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()
	for _, l := range []config.Library{
		{ID: "music", Name: "Music", Path: t.TempDir(), Type: config.MediaTypeAudio},
		{ID: "pics", Name: "Pics", Path: t.TempDir(), Type: config.MediaTypePhoto},
		{ID: "mix", Name: "Mix", Path: t.TempDir(), Type: config.MediaTypeMixed},
		// An explicit choice wins, including alphabetical (path) and an ascending date.
		{ID: "abc", Name: "Abc", Path: t.TempDir(), Type: config.MediaTypeAudio, DefaultSort: "path"},
		{ID: "old", Name: "Old", Path: t.TempDir(), Type: config.MediaTypeVideo,
			DefaultSort: "date", DefaultSortDir: "asc"},
		// A direction with no sort column is ignored: it is the type's default.
		{ID: "dirOnly", Name: "DirOnly", Path: t.TempDir(), Type: config.MediaTypeAudio, DefaultSortDir: "asc"},
	} {
		l := l
		if err := srv.store.CreateLibrary(ctx, &l); err != nil {
			t.Fatal(err)
		}
	}
	w := request(t, h, "GET", "/api/libraries", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body)
	}
	var libs []struct {
		ID               string `json:"id"`
		EffectiveSort    string `json:"effective_sort"`
		EffectiveSortDir string `json:"effective_sort_dir"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &libs); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{
		"clips":   {"date", "desc"}, // the fixture's video library
		"music":   {"mtime", "desc"},
		"pics":    {"date", "desc"},
		"mix":     {"date", "desc"},
		"abc":     {"path", "asc"},
		"old":     {"date", "asc"},
		"dirOnly": {"mtime", "desc"},
	}
	seen := 0
	for _, l := range libs {
		w, ok := want[l.ID]
		if !ok {
			continue
		}
		seen++
		if l.EffectiveSort != w[0] || l.EffectiveSortDir != w[1] {
			t.Errorf("%s: effective sort %s %s, want %s %s", l.ID, l.EffectiveSort, l.EffectiveSortDir, w[0], w[1])
		}
	}
	if seen != len(want) {
		t.Errorf("saw %d of %d libraries in %s", seen, len(want), w.Body)
	}
}

func TestEffectiveSortCapabilityAdvertised(t *testing.T) {
	for _, c := range capabilities {
		if c == "library.effective_sort" {
			return
		}
	}
	t.Error("library.effective_sort is not advertised")
}
