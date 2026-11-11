package similarreport

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/similar"
)

func intp(n int) *int { return &n }

func sample(kind string) *Report {
	return &Report{
		Kind:      kind,
		CreatedAt: time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC),
		CreatedBy: "admin",
		Params:    Params{MaxDifference: 5},
		Libraries: []string{"photos"},
		Groups: []Group{{Members: []Member{
			{ID: "a", Library: "photos", RelPath: "x/1.jpg", Score: intp(0)},
			{ID: "b", Library: "photos", RelPath: "x/2.jpg", Score: intp(3)},
		}}},
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	st := NewStore(filepath.Join(t.TempDir(), "similar"))
	if err := st.Save(sample(similar.KindPhoto)); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load(similar.KindPhoto)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Version != Version || got.CreatedBy != "admin" || got.FileCount() != 2 {
		t.Fatalf("round trip = %+v", got)
	}
	if s := got.Groups[0].Members[0].Score; s == nil || *s != 0 {
		t.Errorf("a photo score of 0 must survive as 0, not vanish: %v", s)
	}
	// Only the final file is left behind — no temp files.
	entries, _ := os.ReadDir(st.dir)
	if len(entries) != 1 || entries[0].Name() != "photo.json" {
		t.Errorf("directory holds %v, want only photo.json", entries)
	}
}

// The report is ids and library-relative paths; the provider's absolute
// path must never reach the file.
func TestSaveNeverWritesAbsolutePaths(t *testing.T) {
	st := NewStore(t.TempDir())
	r := sample(similar.KindPhoto)
	r.Groups[0].Members[0].Found = similar.Entry{Path: "/abs/elsewhere/1.jpg"}
	if err := st.Save(r); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(st.dir, "photo.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(b) {
		t.Fatalf("not JSON: %s", b)
	}
	if strings.Contains(string(b), "/abs/elsewhere") {
		t.Errorf("absolute path leaked into the report: %s", b)
	}
}

func TestLoadWithNoReportIsNil(t *testing.T) {
	for _, dir := range []string{t.TempDir(), filepath.Join(t.TempDir(), "absent"), ""} {
		got, err := NewStore(dir).Load(similar.KindVideo)
		if err != nil || got != nil {
			t.Errorf("Load(%q) = %v, %v; want nil, nil", dir, got, err)
		}
	}
}

func TestKindIsValidated(t *testing.T) {
	st := NewStore(t.TempDir())
	if _, err := st.Load("../../etc/passwd"); err == nil {
		t.Error("Load accepted a path as a kind")
	}
	r := sample("mixed")
	if err := st.Save(r); err == nil {
		t.Error("Save accepted a library type as a kind")
	}
	if err := NewStore("").Save(sample(similar.KindPhoto)); err == nil {
		t.Error("a store with no directory must refuse writes")
	}
}

func TestLoadRefusesNewerFormat(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "audio.json"),
		[]byte(`{"version":99,"kind":"audio","groups":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(dir).Load(similar.KindAudio); err == nil {
		t.Error("a newer report format must be refused, not half-read")
	}
}

// The parsed report is cached by mtime: an unchanged file is not re-read,
// and a replaced one is picked up.
func TestLoadCacheFollowsMtime(t *testing.T) {
	st := NewStore(t.TempDir())
	if err := st.Save(sample(similar.KindPhoto)); err != nil {
		t.Fatal(err)
	}
	first, err := st.Load(similar.KindPhoto)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := st.Load(similar.KindPhoto)
	if again != first {
		t.Error("an unchanged file should be served from the cache")
	}

	r := sample(similar.KindPhoto)
	r.CreatedBy = "someone-else"
	if err := st.Save(r); err != nil {
		t.Fatal(err)
	}
	// Force a distinct mtime: two saves within the filesystem's timestamp
	// granularity must not be what this test depends on.
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(filepath.Join(st.dir, "photo.json"), later, later); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load(similar.KindPhoto)
	if err != nil {
		t.Fatal(err)
	}
	if got.CreatedBy != "someone-else" {
		t.Errorf("replaced report not picked up: created_by = %q", got.CreatedBy)
	}
}

// A mixed library holds photos, video and audio alike, so it must be
// selected for every kind. Comparing the library type to the kind directly
// is the mistake this guards.
func TestHoldsKind(t *testing.T) {
	mixed := config.Library{Type: config.MediaTypeMixed}
	for _, kind := range []string{similar.KindPhoto, similar.KindVideo, similar.KindAudio} {
		if !HoldsKind(mixed, kind) {
			t.Errorf("mixed library should hold %s", kind)
		}
	}
	photo := config.Library{Type: config.MediaTypePhoto}
	if !HoldsKind(photo, similar.KindPhoto) {
		t.Error("photo library should hold photo")
	}
	if HoldsKind(photo, similar.KindVideo) || HoldsKind(photo, similar.KindAudio) {
		t.Error("photo library should hold only photos")
	}
}

// Resolve stores ids and relative paths, drops what the index does not
// know, and gives a score to photos only — video results carry none, and a
// stored 0 would read as "identical".
// czkawka reports canonical paths, so a library registered through a
// symlink must still resolve its members.
func TestResolveThroughSymlinkedBase(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(root, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	libs := []config.Library{{ID: "pics", Path: link, Type: config.MediaTypePhoto}}
	var ids []string
	for _, p := range []string{"a.jpg", "b.jpg"} {
		id := db.NewID()
		if err := s.PutFile(ctx, db.File{ID: id, Library: "pics", Path: p, Type: "photo", Mtime: 1, Size: 1}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	groups := []similar.Group{{Files: []similar.Entry{
		{Path: filepath.Join(real, "a.jpg")}, {Path: filepath.Join(real, "b.jpg"), Difference: 2},
	}}}
	rep, err := Resolve(ctx, s, libs, similar.KindPhoto, groups)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Groups) != 1 || rep.Unindexed != 0 {
		t.Fatalf("groups=%d unindexed=%d, want 1/0", len(rep.Groups), rep.Unindexed)
	}
	m := rep.Groups[0].Members
	if m[0].ID != ids[0] || m[1].ID != ids[1] || m[1].RelPath != "b.jpg" || m[0].Library != "pics" {
		t.Errorf("members = %+v", m)
	}
}

func TestResolve(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	root := t.TempDir()
	clips := filepath.Join(root, "clips")
	libs := []config.Library{{ID: "clips", Path: clips, Type: config.MediaTypeMixed}}
	put := func(path string) string {
		id := db.NewID()
		if err := s.PutFile(ctx, db.File{ID: id, Library: "clips", Path: path, Type: "video", Mtime: 1, Size: 1}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, b := put("a.mp4"), put("b.mp4")
	groups := []similar.Group{
		{Files: []similar.Entry{{Path: filepath.Join(clips, "a.mp4")}, {Path: filepath.Join(clips, "b.mp4")}}},
		// One indexed, one not: the group falls below two and is dropped.
		{Files: []similar.Entry{{Path: filepath.Join(clips, "a.mp4")}, {Path: filepath.Join(clips, "unindexed.mp4")}}},
	}
	rep, err := Resolve(ctx, s, libs, similar.KindVideo, groups)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Groups) != 1 || rep.Unindexed != 1 || rep.DroppedGroups != 1 {
		t.Fatalf("groups=%d unindexed=%d dropped=%d, want 1/1/1", len(rep.Groups), rep.Unindexed, rep.DroppedGroups)
	}
	m := rep.Groups[0].Members
	if m[0].ID != a || m[1].ID != b || m[0].RelPath != "a.mp4" || m[0].Library != "clips" {
		t.Errorf("members = %+v", m)
	}
	if m[0].Score != nil || m[1].Score != nil {
		t.Error("video members must carry no score")
	}
	if rep.Kind != similar.KindVideo || len(rep.Libraries) != 1 || rep.Version != Version {
		t.Errorf("report header = %+v", rep)
	}
}
