package cli

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/similar"
)

// put indexes one file and returns its record id.
func put(t *testing.T, s *db.Store, library, path string) string {
	t.Helper()
	ctx := context.Background()
	id := db.NewID()
	err := s.PutFile(ctx, db.File{
		ID: id, Library: library, Path: path, Type: "photo", Mtime: 1, Size: 10,
	})
	if err != nil {
		t.Fatalf("PutFile %s/%s: %v", library, path, err)
	}
	return id
}

// resolveGroups is where czkawka's absolute paths become library ids,
// library-relative paths and record ids. The cross-library case is the point
// of the feature — the same photo held in two libraries — so it is the case
// asserted here.
func TestResolveGroupsCrossLibrary(t *testing.T) {
	s := mtest.Store(t)
	root := t.TempDir()
	photos := filepath.Join(root, "photos")
	mixed := filepath.Join(root, "mixed")
	libs := []config.Library{
		{ID: "photos", Path: photos, Type: config.MediaTypePhoto},
		{ID: "mixed", Path: mixed, Type: config.MediaTypeMixed},
	}
	wantA := put(t, s, "photos", "2024/sunset.jpg")
	wantB := put(t, s, "mixed", "copies/sunset-small.jpg")

	groups := []similar.Group{{Files: []similar.Entry{
		{Path: filepath.Join(photos, "2024/sunset.jpg"), Size: 100, Width: 1200, Height: 900},
		{Path: filepath.Join(mixed, "copies/sunset-small.jpg"), Size: 40, Width: 600, Height: 450, Difference: 3},
	}}}

	res, err := resolveGroups(context.Background(), s, libs, similar.KindPhoto, []string{"photos", "mixed"}, groups)
	if err != nil {
		t.Fatalf("resolveGroups: %v", err)
	}
	if res.GroupCount != 1 || res.FileCount != 2 {
		t.Fatalf("got %d groups / %d files, want 1/2", res.GroupCount, res.FileCount)
	}
	got := res.Groups[0].Files
	if got[0].Library != "photos" || got[0].Path != "2024/sunset.jpg" || got[0].ID != wantA {
		t.Errorf("first member = %+v, want photos/2024/sunset.jpg id %s", got[0], wantA)
	}
	if got[1].Library != "mixed" || got[1].Path != "copies/sunset-small.jpg" || got[1].ID != wantB {
		t.Errorf("second member = %+v, want mixed/copies/sunset-small.jpg id %s", got[1], wantB)
	}
	if got[1].Difference != 3 {
		t.Errorf("difference = %d, want 3", got[1].Difference)
	}
	if res.Unindexed != 0 {
		t.Errorf("unindexed = %d, want 0", res.Unindexed)
	}
}

// A file on disk but not in the index has no record id, so it cannot feed
// the id-based bulk actions and is dropped — but it must be counted, because
// a group that looks like two copies when it is really three is a bad basis
// for deleting one.
func TestResolveGroupsCountsUnindexed(t *testing.T) {
	s := mtest.Store(t)
	root := t.TempDir()
	libs := []config.Library{{ID: "photos", Path: root, Type: config.MediaTypePhoto}}
	put(t, s, "photos", "a.jpg")
	put(t, s, "photos", "b.jpg")

	groups := []similar.Group{{Files: []similar.Entry{
		{Path: filepath.Join(root, "a.jpg")},
		{Path: filepath.Join(root, "b.jpg")},
		{Path: filepath.Join(root, "never-scanned.jpg")},
	}}}

	res, err := resolveGroups(context.Background(), s, libs, similar.KindPhoto, []string{"photos"}, groups)
	if err != nil {
		t.Fatalf("resolveGroups: %v", err)
	}
	if res.FileCount != 2 {
		t.Errorf("file count = %d, want 2", res.FileCount)
	}
	if res.Unindexed != 1 {
		t.Errorf("unindexed = %d, want 1", res.Unindexed)
	}
	if res.DroppedGroups != 0 {
		t.Errorf("dropped groups = %d, want 0", res.DroppedGroups)
	}
}

// Removing unindexed members can leave a single file, which is no longer a
// comparison. The group is not shown, and that fact is reported rather than
// left to look like the match never existed.
func TestResolveGroupsDropsSingletons(t *testing.T) {
	s := mtest.Store(t)
	root := t.TempDir()
	libs := []config.Library{{ID: "photos", Path: root, Type: config.MediaTypePhoto}}
	put(t, s, "photos", "kept.jpg")

	groups := []similar.Group{{Files: []similar.Entry{
		{Path: filepath.Join(root, "kept.jpg")},
		{Path: filepath.Join(root, "unscanned.jpg")},
	}}}

	res, err := resolveGroups(context.Background(), s, libs, similar.KindPhoto, []string{"photos"}, groups)
	if err != nil {
		t.Fatalf("resolveGroups: %v", err)
	}
	if res.GroupCount != 0 {
		t.Errorf("group count = %d, want 0", res.GroupCount)
	}
	if res.Unindexed != 1 || res.DroppedGroups != 1 {
		t.Errorf("unindexed = %d, dropped = %d, want 1/1", res.Unindexed, res.DroppedGroups)
	}
}

// A path outside every library cannot be attributed to one. czkawka only
// walks the directories we name, so this means a library was repointed or
// removed mid-run; it must not be silently attributed to the wrong library.
func TestResolveGroupsIgnoresForeignPaths(t *testing.T) {
	s := mtest.Store(t)
	root := t.TempDir()
	libs := []config.Library{{ID: "photos", Path: filepath.Join(root, "photos"), Type: config.MediaTypePhoto}}
	put(t, s, "photos", "a.jpg")

	groups := []similar.Group{{Files: []similar.Entry{
		{Path: filepath.Join(root, "photos", "a.jpg")},
		{Path: filepath.Join(root, "elsewhere", "b.jpg")},
	}}}

	res, err := resolveGroups(context.Background(), s, libs, similar.KindPhoto, []string{"photos"}, groups)
	if err != nil {
		t.Fatalf("resolveGroups: %v", err)
	}
	if res.GroupCount != 0 || res.Unindexed != 1 {
		t.Errorf("groups = %d, unindexed = %d, want 0/1", res.GroupCount, res.Unindexed)
	}
}

// The detail column is the one thing that differs by kind: what a user needs
// in order to choose which copy to keep.
func TestSimilarDetail(t *testing.T) {
	f := similarFile{Width: 1200, Height: 900, Duration: 95, Bitrate: 192}
	if got := similarDetail(similar.KindPhoto, f); got != "1200x900" {
		t.Errorf("photo detail = %q", got)
	}
	if got := similarDetail(similar.KindVideo, f); got != "1200x900, 1:35" {
		t.Errorf("video detail = %q", got)
	}
	if got := similarDetail(similar.KindAudio, f); got != "192 kbps, 1:35" {
		t.Errorf("audio detail = %q", got)
	}
}

func TestDurationLabel(t *testing.T) {
	for _, tt := range []struct {
		sec  float64
		want string
	}{
		{0, "-"},
		{-1, "-"},
		{9, "0:09"},
		{95, "1:35"},
		{3600, "1:00:00"},
		{3725, "1:02:05"},
	} {
		if got := durationLabel(tt.sec); got != tt.want {
			t.Errorf("durationLabel(%v) = %q, want %q", tt.sec, got, tt.want)
		}
	}
}

// The difference column is meaningful for photos only; czkawka reports no
// per-file score for video or audio, so a 0 there must not be rendered as
// "identical".
func TestSimilarRowsDiffColumnPhotoOnly(t *testing.T) {
	res := &similarResult{
		Kind: similar.KindVideo,
		Groups: []similarGroup{{Files: []similarFile{
			{Library: "a", Path: "x.mp4"}, {Library: "b", Path: "y.mp4"},
		}}},
	}
	_, rows := similarRows(res)
	for _, r := range rows {
		if r[4] != "" {
			t.Errorf("video diff column = %q, want empty", r[4])
		}
	}
	res.Kind = similar.KindPhoto
	if _, rows = similarRows(res); rows[0][4] != "0" {
		t.Errorf("photo diff column = %q, want 0", rows[0][4])
	}
}
