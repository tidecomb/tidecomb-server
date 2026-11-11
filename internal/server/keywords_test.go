package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/keywords"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// TestBatchKeywordsAddReplace exercises the bulk keyword edit end to end
// against synthesized m4a files: "add" unions with each file's existing
// keywords, "replace" overwrites, and both the on-disk atom and the searchable
// index reflect the change. Skips without ffmpeg/kid3-cli.
func TestBatchKeywordsAddReplace(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if !tagwrite.Available() {
		t.Skip("kid3-cli not available")
	}
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()

	mk := func(name string) db.File {
		src := filepath.Join(libPath, name)
		if out, err := exec.Command("ffmpeg", "-v", "error",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
			"-c:a", "aac", "-y", src).CombinedOutput(); err != nil {
			t.Skipf("synthesizing %s: %v: %s", name, err, out)
		}
		return db.File{ID: db.NewID(), Library: "music", Path: name, Type: "audio", LastSeen: 1}
	}

	lib := config.Library{ID: "music", Name: "Music", Path: libPath, Type: config.MediaTypeAudio}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	// clip1 already carries a keyword; clip2 has none.
	clip1 := mk("clip1.m4a")
	clip1.Keywords = []string{"old"}
	clip2 := mk("clip2.m4a")
	for _, f := range []db.File{clip1, clip2} {
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
	}

	// Maintenance off: a test must not acquire a background ticker that
	// could fire a real scan underneath it.
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })

	fileKeywords := func(name string) []string {
		tags, err := mp4tags.ParseFile(filepath.Join(libPath, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return keywords.Split(tags.Keywords)
	}
	searchHits := func(kw string) []string {
		rs, _, err := search.Run(ctx, s, search.Query{Library: "music", Keyword: kw})
		if err != nil {
			t.Fatalf("search %q: %v", kw, err)
		}
		var out []string
		for _, r := range rs {
			out = append(out, r.Path)
		}
		sort.Strings(out)
		return out
	}
	apply := func(mode string, kws ...string) {
		body := map[string]any{
			"selector":     map[string]any{"ids": []string{clip1.ID, clip2.ID}},
			"patch":        map[string]any{"keywords": kws},
			"keyword_mode": mode,
		}
		w := postJSON(t, h, "/api/files/batch", "secret", body)
		if w.Code != http.StatusOK {
			t.Fatalf("batch %s code %d: %s", mode, w.Code, w.Body)
		}
		var res batchResult
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if res.Updated != 2 {
			t.Fatalf("%s: updated=%d, want 2 (failed=%+v skipped=%+v)", mode, res.Updated, res.Failed, res.Skipped)
		}
	}

	// ADD "game" — clip1 unions to {old, game}, clip2 becomes {game}.
	apply("add", "game")
	if got := fileKeywords("clip1.m4a"); !sameSet(got, []string{"game", "old"}) {
		t.Errorf("clip1 after add: %v", got)
	}
	if got := fileKeywords("clip2.m4a"); !sameSet(got, []string{"game"}) {
		t.Errorf("clip2 after add: %v", got)
	}
	if got := searchHits("game"); !sameSet(got, []string{"clip1.m4a", "clip2.m4a"}) {
		t.Errorf("search game: %v", got)
	}
	if got := searchHits("old"); !sameSet(got, []string{"clip1.m4a"}) {
		t.Errorf("search old: %v", got)
	}

	// REPLACE with "final" — both files end with exactly {final}.
	apply("replace", "Final") // mixed case: normalization lowercases it
	for _, name := range []string{"clip1.m4a", "clip2.m4a"} {
		if got := fileKeywords(name); !sameSet(got, []string{"final"}) {
			t.Errorf("%s after replace: %v", name, got)
		}
	}
	if got := searchHits("final"); !sameSet(got, []string{"clip1.m4a", "clip2.m4a"}) {
		t.Errorf("search final: %v", got)
	}
	if got := searchHits("game"); len(got) != 0 {
		t.Errorf("search game after replace: %v, want none", got)
	}
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	a = append([]string(nil), a...)
	b = append([]string(nil), b...)
	sort.Strings(a)
	sort.Strings(b)
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
