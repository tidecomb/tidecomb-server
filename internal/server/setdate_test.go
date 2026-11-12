package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/dateset"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// setDateExpected is the date string the action derives from a unix mtime,
// using the same local-time layout as the handler.
func setDateExpected(mtime int64) string {
	return dateset.FromMtime(mtime)
}

// setDateServer seeds an audio library with three files: one with no date
// (will be planned), one whose date already equals its mtime date (will be
// unchanged), and one whose date is a different, deliberately non-mtime
// value — e.g. a manual correction — which must also report unchanged: a
// file already carrying any date is left alone, not overwritten toward
// what its (possibly since-advanced) mtime would now produce. Returns the
// handler, store, base path, and ids by key.
func setDateServer(t *testing.T) (http.Handler, *db.Store, string, map[string]string) {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()

	write := func(rel string) {
		p := filepath.Join(libPath, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("audio-"+rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.m4a")
	write("b.m4a")
	write("c.m4a")

	lib := config.Library{ID: "music", Name: "Music", Path: libPath, Type: config.MediaTypeAudio}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}

	const dated = int64(1_600_000_000)
	// a has no date -> planned; b already carries its mtime date ->
	// unchanged; c carries a date that does not match its mtime (e.g. a
	// manual correction, or mtime having since advanced past a prior
	// backfill) -> also unchanged, since any existing date is left alone.
	a := db.File{ID: db.NewID(), Library: "music", Path: "a.m4a", Type: "audio",
		Size: 10, Mtime: dated, LastSeen: 1, Title: "A"}
	b := db.File{ID: db.NewID(), Library: "music", Path: "b.m4a", Type: "audio",
		Size: 10, Mtime: dated, LastSeen: 1, Title: "B", Date: setDateExpected(dated)}
	c := db.File{ID: db.NewID(), Library: "music", Path: "c.m4a", Type: "audio",
		Size: 10, Mtime: dated, LastSeen: 1, Title: "C", Date: "1970-01-01 00:00:00"}
	for _, f := range []db.File{a, b, c} {
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	ids := map[string]string{"a": a.ID, "b": b.ID, "c": c.ID}

	// Maintenance off: a test must not acquire a background ticker that
	// could fire a real scan underneath it.
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return h, s, libPath, ids
}

// TestSetDateSummary verifies the preview (no tool, no filesystem change):
// a dateless file is planned with the mtime-derived date, and a file that
// already carries that date reports unchanged.
func TestSetDateSummary(t *testing.T) {
	h, _, _, ids := setDateServer(t)
	sel := map[string]any{"selector": map[string]any{"ids": []string{ids["a"], ids["b"]}}}

	w := postJSON(t, h, "/api/files/setdate/summary", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("summary code %d: %s", w.Code, w.Body)
	}
	var sum setDateSummaryResp
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Planned != 1 {
		t.Fatalf("planned = %d, want 1; items = %+v", sum.Planned, sum.Items)
	}
	want := setDateExpected(1_600_000_000)
	byID := map[string]setDateItem{}
	for _, it := range sum.Items {
		byID[it.ID] = it
	}
	if a := byID[ids["a"]]; a.Status != setDatePlanned || a.Next != want || a.Current != "" {
		t.Errorf("a = %+v, want planned next=%q current empty", a, want)
	}
	if b := byID[ids["b"]]; b.Status != setDateUnchanged {
		t.Errorf("b status = %s, want unchanged", b.Status)
	}
}

// TestSetDateSummaryKeepsDateThatDoesNotMatchMtime is the regression test
// for buildSetDatePlan's status logic: a file's date used to be compared
// against what its *current* mtime would produce, which only worked because
// writes preserved mtime forever. Now that they don't (internal/fsattr),
// that comparison would re-flag every already-dated file as needing an
// update on every mtime drift — including from the write this very action
// just made — silently replacing a correct historical date with "today" on
// a second run. Any non-empty date must report unchanged, full stop.
func TestSetDateSummaryKeepsDateThatDoesNotMatchMtime(t *testing.T) {
	h, _, _, ids := setDateServer(t)
	sel := map[string]any{"selector": map[string]any{"ids": []string{ids["c"]}}}

	w := postJSON(t, h, "/api/files/setdate/summary", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("summary code %d: %s", w.Code, w.Body)
	}
	var sum setDateSummaryResp
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Planned != 0 {
		t.Fatalf("planned = %d, want 0; items = %+v", sum.Planned, sum.Items)
	}
	if len(sum.Items) != 1 || sum.Items[0].Status != setDateUnchanged {
		t.Errorf("items = %+v, want one unchanged item", sum.Items)
	}
}

// TestSetDateForbidden verifies a viewer without write access cannot set
// dates: every file reports blocked, nothing changes.
func TestSetDateForbidden(t *testing.T) {
	h, _, _, ids := setDateServer(t)

	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"music":"viewer"}}`)
	cookie := login(t, h, "viewer1", "passphrase1")

	body := `{"selector":{"ids":["` + ids["a"] + `"]}}`
	w := jsonReq(t, h, "POST", "/api/files/setdate", body, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("apply code %d: %s", w.Code, w.Body)
	}
	var res setDateResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Updated != 0 {
		t.Errorf("viewer updated %d files, want 0", res.Updated)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Reason != "no write access" {
		t.Errorf("want one no-write-access skip, got %+v", res.Skipped)
	}
}

// TestSetDateApply exercises the real write path against a synthesized m4a:
// the date tag is written from the file's mtime, the stored date matches,
// and the file's mtime is preserved. Skips when ffmpeg or kid3-cli are
// absent, keeping the rest of the suite hermetic.
func TestSetDateApply(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if !tagwrite.Available() {
		t.Skip("kid3-cli not available")
	}
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()

	src := filepath.Join(libPath, "clip.m4a")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:a", "aac", "-y", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
	// A known mtime the action should convert to a date.
	mt := time.Date(2021, 6, 18, 14, 30, 0, 0, time.Local)
	if err := os.Chtimes(src, mt, mt); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}

	lib := config.Library{ID: "music", Name: "Music", Path: libPath, Type: config.MediaTypeAudio}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	f := db.File{ID: db.NewID(), Library: "music", Path: "clip.m4a", Type: "audio",
		Size: st.Size(), Mtime: st.ModTime().Unix(), LastSeen: 1}
	if err := s.PutFile(ctx, f); err != nil {
		t.Fatal(err)
	}

	// Maintenance off: a test must not acquire a background ticker that
	// could fire a real scan underneath it.
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	sel := map[string]any{"selector": map[string]any{"ids": []string{f.ID}}}
	w := postJSON(t, h, "/api/files/setdate", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("apply code %d: %s", w.Code, w.Body)
	}
	var res setDateResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Updated != 1 {
		t.Fatalf("updated = %d, want 1; failed=%+v skipped=%+v", res.Updated, res.Failed, res.Skipped)
	}

	want := mt.Format(dateset.Layout)

	// The date tag is written on disk (kid3 may format ©day slightly
	// differently, so assert it carries at least the date portion).
	tags, err := mp4tags.ParseFile(src)
	if err != nil {
		t.Fatalf("read back tags: %v", err)
	}
	if !strings.Contains(tags.Date, "2021-06-18") {
		t.Errorf("on-disk date = %q, want to contain 2021-06-18", tags.Date)
	}

	// The stored date is the full derived string, and mtime is preserved.
	files, err := s.SearchFiles(ctx, "id = ?", []any{f.ID}, "", 1, 0)
	if err != nil || len(files) != 1 {
		t.Fatalf("read back file: %v (n=%d)", err, len(files))
	}
	if files[0].Date != want {
		t.Errorf("stored date = %q, want %q", files[0].Date, want)
	}
	st2, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	if !st2.ModTime().After(st.ModTime()) {
		t.Errorf("mtime = %v, want it advanced past %v (the write must not restamp to the original)", st2.ModTime(), st.ModTime())
	}

	// Idempotent: a second summary now reports the file unchanged — because
	// it already has a date, not because mtime stayed fixed (it doesn't
	// any more; see the comment on buildSetDatePlan's status logic).
	w = postJSON(t, h, "/api/files/setdate/summary", "secret", sel)
	var sum setDateSummaryResp
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Planned != 0 {
		t.Errorf("second summary planned = %d, want 0 (items %+v)", sum.Planned, sum.Items)
	}
}
