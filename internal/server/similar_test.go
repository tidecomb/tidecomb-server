package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/similar"
	"github.com/tidecomb/tidecomb-server/internal/similarreport"
)

// similarFixture is a server with two photo-holding libraries — "pics"
// (photo) and "more" (mixed, so a report spans library types) — a data
// directory to keep reports in, and the record ids of the files seeded in
// each, keyed by path.
type similarFixture struct {
	srv   *Server
	h     http.Handler
	store *db.Store
	ids   map[string]string // "library/path" -> record id
}

func newSimilarFixture(t *testing.T) *similarFixture {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()
	for _, lib := range []config.Library{
		{ID: "pics", Name: "Pics", Path: t.TempDir(), Type: config.MediaTypePhoto},
		{ID: "more", Name: "More", Path: t.TempDir(), Type: config.MediaTypeMixed},
	} {
		if err := s.CreateLibrary(ctx, &lib); err != nil {
			t.Fatal(err)
		}
	}
	f := &similarFixture{store: s, ids: map[string]string{}}
	for _, lp := range []string{
		"pics/a1.jpg", "pics/a2.jpg", "pics/a3.jpg",
		"pics/b1.jpg", "pics/b2.jpg",
		"pics/c1.jpg", "more/c2.jpg",
	} {
		lib, path := filepath.Split(lp)
		lib = filepath.Clean(lib)
		id := db.NewID()
		if err := s.PutFile(ctx, db.File{ID: id, Library: lib, Path: path, Type: "photo",
			Size: 10, Mtime: 1, LastSeen: 1}); err != nil {
			t.Fatal(err)
		}
		f.ids[lp] = id
	}
	f.srv, f.h = newServer(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
	return f
}

// member builds a stored report member from a seeded "library/path".
func (f *similarFixture) member(lp string, score int) similarreport.Member {
	lib, path := filepath.Split(lp)
	return similarreport.Member{ID: f.ids[lp], Library: filepath.Clean(lib), RelPath: path, Score: &score}
}

// save writes a photo report of three groups: a1/a2/a3 in one library, b1/b2
// in one library, and c1/c2 spanning both.
func (f *similarFixture) save(t *testing.T, createdBy string) {
	t.Helper()
	rep := &similarreport.Report{
		Kind: similar.KindPhoto, CreatedAt: time.Date(2026, 9, 25, 9, 0, 0, 0, time.UTC),
		CreatedBy: createdBy, Params: similarreport.Params{MaxDifference: 5},
		Libraries: []string{"pics", "more"},
		Groups: []similarreport.Group{
			{Members: []similarreport.Member{f.member("pics/a1.jpg", 0), f.member("pics/a2.jpg", 2), f.member("pics/a3.jpg", 4)}},
			{Members: []similarreport.Member{f.member("pics/b1.jpg", 0), f.member("pics/b2.jpg", 1)}},
			{Members: []similarreport.Member{f.member("pics/c1.jpg", 0), f.member("more/c2.jpg", 3)}},
		},
	}
	if err := f.srv.similarReports.Save(rep); err != nil {
		t.Fatal(err)
	}
}

func getSimilar(t *testing.T, h http.Handler, kind string, cookie *http.Cookie) similarResp {
	t.Helper()
	// A nil cookie means the admin token.
	path := "/api/tools/similar?kind=" + kind
	var rec *httptest.ResponseRecorder
	if cookie == nil {
		rec = request(t, h, "GET", path, "secret")
	} else {
		rec = jsonReq(t, h, "GET", path, "", cookie)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("GET similar %s: %d %s", kind, rec.Code, rec.Body)
	}
	var got similarResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// groupIDs flattens a response to its member ids per group, for comparison.
func groupIDs(resp similarResp) [][]string {
	out := make([][]string, len(resp.Groups))
	for i, g := range resp.Groups {
		for _, m := range g.Members {
			out[i] = append(out[i], m.ID)
		}
	}
	return out
}

// No run yet is a 200 with empty groups and no created_at, so the page can
// say "No report yet" rather than handle an error.
func TestSimilarNoReport(t *testing.T) {
	f := newSimilarFixture(t)
	w := request(t, f.h, "GET", "/api/tools/similar?kind=video", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["groups"]) != "[]" {
		t.Errorf("groups = %s, want []", raw["groups"])
	}
	if _, ok := raw["created_at"]; ok {
		t.Errorf("created_at present with no report: %s", w.Body)
	}
	if _, ok := raw["available"]; !ok {
		t.Error("available must always be present")
	}
}

func TestSimilarRejectsUnknownKind(t *testing.T) {
	f := newSimilarFixture(t)
	for _, kind := range []string{"", "mixed", "../x"} {
		if w := request(t, f.h, "GET", "/api/tools/similar?kind="+kind, "secret"); w.Code != http.StatusBadRequest {
			t.Errorf("kind %q: got %d, want 400", kind, w.Code)
		}
	}
}

func TestSimilarRequiresAuth(t *testing.T) {
	f := newSimilarFixture(t)
	if w := request(t, f.h, "GET", "/api/tools/similar?kind=photo", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", w.Code)
	}
}

// An intact report comes back whole, as current index rows, with the
// run's header and photo scores — including a first member's 0.
func TestSimilarServesReport(t *testing.T) {
	f := newSimilarFixture(t)
	f.save(t, "admin")
	got := getSimilar(t, f.h, "photo", nil)
	if got.GroupCount != 3 || got.FileCount != 7 || got.Gone != 0 || got.Hidden != 0 {
		t.Fatalf("counts = %d groups / %d files / %d gone / %d hidden", got.GroupCount, got.FileCount, got.Gone, got.Hidden)
	}
	if got.CreatedAt == nil || got.CreatedBy != "admin" || got.Params == nil || got.Params.MaxDifference != 5 {
		t.Errorf("header = %+v / %q / %+v", got.CreatedAt, got.CreatedBy, got.Params)
	}
	first := got.Groups[0].Members[0]
	if first.Path != "a1.jpg" || first.Library != "pics" || first.Type != "photo" {
		t.Errorf("first member = %+v", first.Result)
	}
	if first.Score == nil || *first.Score != 0 {
		t.Errorf("first member's score must be 0, present: %v", first.Score)
	}
}

// A deleted member stops resolving and is counted in gone; its group
// survives while two members remain.
func TestSimilarDeletedMemberVanishes(t *testing.T) {
	f := newSimilarFixture(t)
	f.save(t, "admin")
	if _, err := f.store.DeleteFile(t.Context(), "pics", f.ids["pics/a3.jpg"]); err != nil {
		t.Fatal(err)
	}
	got := getSimilar(t, f.h, "photo", nil)
	if got.Gone != 1 || got.GroupCount != 3 {
		t.Fatalf("gone = %d, groups = %d; want 1, 3", got.Gone, got.GroupCount)
	}
	want := []string{f.ids["pics/a1.jpg"], f.ids["pics/a2.jpg"]}
	if ids := groupIDs(got)[0]; !slices.Equal(ids, want) {
		t.Errorf("group a = %v, want %v", ids, want)
	}
}

// A group left with one resolvable member is no longer a comparison, and
// disappears.
func TestSimilarGroupBelowTwoDisappears(t *testing.T) {
	f := newSimilarFixture(t)
	f.save(t, "admin")
	if _, err := f.store.DeleteFile(t.Context(), "pics", f.ids["pics/b2.jpg"]); err != nil {
		t.Fatal(err)
	}
	got := getSimilar(t, f.h, "photo", nil)
	if got.GroupCount != 2 || got.Gone != 1 || got.FileCount != 5 {
		t.Fatalf("groups = %d, gone = %d, files = %d; want 2, 1, 5", got.GroupCount, got.Gone, got.FileCount)
	}
	for _, g := range got.Groups {
		for _, m := range g.Members {
			if m.ID == f.ids["pics/b1.jpg"] {
				t.Error("the lone survivor of group b is still shown")
			}
		}
	}
}

// An in-library move (organize, move, a scan-detected rename) keeps the id,
// so the member keeps its place and shows its new path — the report file is
// not what changed.
func TestSimilarMovedMemberKeepsPlace(t *testing.T) {
	f := newSimilarFixture(t)
	f.save(t, "admin")
	if err := f.store.MoveFile(t.Context(), "pics", f.ids["pics/a2.jpg"], "sorted/a2.jpg", 10, 1); err != nil {
		t.Fatal(err)
	}
	got := getSimilar(t, f.h, "photo", nil)
	if got.Gone != 0 || got.GroupCount != 3 {
		t.Fatalf("gone = %d, groups = %d; want 0, 3", got.Gone, got.GroupCount)
	}
	m := got.Groups[0].Members[1]
	if m.ID != f.ids["pics/a2.jpg"] || m.Path != "sorted/a2.jpg" {
		t.Errorf("moved member = %s at %q, want %s at sorted/a2.jpg", m.ID, m.Path, f.ids["pics/a2.jpg"])
	}
}

// A cross-library move mints a new id in the destination, so the report's
// id no longer resolves and the member drops out, even though a file with
// the same name exists elsewhere.
func TestSimilarCrossLibraryMoveDropsOut(t *testing.T) {
	f := newSimilarFixture(t)
	f.save(t, "admin")
	ctx := t.Context()
	if _, err := f.store.DeleteFile(ctx, "pics", f.ids["pics/a1.jpg"]); err != nil {
		t.Fatal(err)
	}
	if err := f.store.PutFile(ctx, db.File{Library: "more", Path: "a1.jpg", Type: "photo",
		Size: 10, Mtime: 1, LastSeen: 1}); err != nil {
		t.Fatal(err)
	}
	got := getSimilar(t, f.h, "photo", nil)
	if got.Gone != 1 {
		t.Fatalf("gone = %d, want 1", got.Gone)
	}
	want := []string{f.ids["pics/a2.jpg"], f.ids["pics/a3.jpg"]}
	if ids := groupIDs(got)[0]; !slices.Equal(ids, want) {
		t.Errorf("group a = %v, want %v", ids, want)
	}
}

// A reader sees only members in libraries they can read. Members elsewhere
// are counted as hidden rather than gone, and a group left with one visible
// member disappears for them without changing what an admin sees.
func TestSimilarHiddenLibrary(t *testing.T) {
	f := newSimilarFixture(t)
	f.save(t, "admin")
	createUser(t, f.h, `{"username":"viewer1","password":"passphrase1","roles":{"pics":"viewer"}}`)
	createUser(t, f.h, `{"username":"outsider","password":"passphrase1"}`)

	got := getSimilar(t, f.h, "photo", login(t, f.h, "viewer1", "passphrase1"))
	if got.GroupCount != 2 || got.Hidden != 1 || got.Gone != 0 {
		t.Fatalf("viewer: groups = %d, hidden = %d, gone = %d; want 2, 1, 0", got.GroupCount, got.Hidden, got.Gone)
	}
	for _, g := range got.Groups {
		for _, m := range g.Members {
			if m.Library != "pics" {
				t.Errorf("viewer shown a member of %q", m.Library)
			}
		}
	}

	// No readable libraries at all must scope to nothing, never widen to
	// everything.
	got = getSimilar(t, f.h, "photo", login(t, f.h, "outsider", "passphrase1"))
	if got.GroupCount != 0 || got.FileCount != 0 || got.Hidden != 7 {
		t.Fatalf("outsider: groups = %d, files = %d, hidden = %d; want 0, 0, 7", got.GroupCount, got.FileCount, got.Hidden)
	}
	if got.CreatedAt == nil {
		t.Error("outsider should still see that a report exists")
	}

	if admin := getSimilar(t, f.h, "photo", nil); admin.GroupCount != 3 || admin.Hidden != 0 {
		t.Errorf("admin: groups = %d, hidden = %d; want 3, 0", admin.GroupCount, admin.Hidden)
	}
}

// The parsed report is cached by the file's mtime; a new report written in
// its place is what the next page load shows.
func TestSimilarPicksUpReplacedReport(t *testing.T) {
	f := newSimilarFixture(t)
	f.save(t, "first-admin")
	if got := getSimilar(t, f.h, "photo", nil); got.CreatedBy != "first-admin" {
		t.Fatalf("created_by = %q", got.CreatedBy)
	}
	f.save(t, "second-admin")
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(filepath.Join(f.srv.dataDir, "similar", "photo.json"), later, later); err != nil {
		t.Fatal(err)
	}
	if got := getSimilar(t, f.h, "photo", nil); got.CreatedBy != "second-admin" {
		t.Errorf("created_by = %q after replacement, want second-admin", got.CreatedBy)
	}
}

func TestSimilarCapabilityAdvertised(t *testing.T) {
	f := newSimilarFixture(t)
	var info versionInfo
	if err := json.Unmarshal(request(t, f.h, "GET", "/api/version", "secret").Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(info.Capabilities, "tools.similar") {
		t.Errorf("tools.similar not advertised: %v", info.Capabilities)
	}
}

// Groups come largest total first, whatever order the run found them in,
// and each group's members keep the run's order — the first is the one the
// scores are measured from.
func TestSimilarLargestGroupFirst(t *testing.T) {
	f := newSimilarFixture(t)
	f.save(t, "admin")
	// b grows past a (30 bytes); c stays at 20.
	if err := f.store.ApplyPatches(t.Context(), []db.Patch{
		{ID: f.ids["pics/b2.jpg"], Set: map[string]any{"size": 1000}},
	}); err != nil {
		t.Fatal(err)
	}
	got := groupIDs(getSimilar(t, f.h, "photo", nil))
	want := [][]string{
		{f.ids["pics/b1.jpg"], f.ids["pics/b2.jpg"]},
		{f.ids["pics/a1.jpg"], f.ids["pics/a2.jpg"], f.ids["pics/a3.jpg"]},
		{f.ids["pics/c1.jpg"], f.ids["more/c2.jpg"]},
	}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("groups = %v, want %v", got, want)
	}
}

// The run's scan time rides the saved report to the response, so an admin
// can estimate a rescan; a report without one omits the field.
func TestSimilarServesScanSeconds(t *testing.T) {
	f := newSimilarFixture(t)
	f.save(t, "admin")
	if got := getSimilar(t, f.h, "photo", nil); got.ScanSeconds != 0 {
		t.Fatalf("older report scan_seconds = %v, want absent", got.ScanSeconds)
	}
	rep, err := f.srv.similarReports.Load(similar.KindPhoto)
	if err != nil {
		t.Fatal(err)
	}
	rep.ScanSeconds = 7512.5
	if err := f.srv.similarReports.Save(rep); err != nil {
		t.Fatal(err)
	}
	if got := getSimilar(t, f.h, "photo", nil); got.ScanSeconds != 7512.5 {
		t.Errorf("scan_seconds = %v, want 7512.5", got.ScanSeconds)
	}
}
