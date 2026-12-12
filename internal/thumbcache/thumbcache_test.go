package thumbcache

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

func TestParseName(t *testing.T) {
	id := db.NewID()
	cases := []struct {
		name   string
		wantID string
		wantMt int64
		wantOK bool
	}{
		// The shape the server writes today, size included. This is the
		// second regression of the same kind: size joined serveImage's
		// cache key without joining the parser, so every render written
		// since was skipped as "not one of ours" and the prune removed
		// nothing in production — again.
		{"thumb640-" + id + "-1764642553-4096-5.jpg", id, 1764642553, true},
		{"thumb160-" + id + "-1764642553-0-0.jpg", id, 1764642553, true},
		{"thumb320-" + id + "-1764642553-999-12.5.jpg", id, 1764642553, true},
		{"view3840-" + id + "-1764642553-4096-0.jpg", id, 1764642553, true},
		{"full6000-" + id + "-1764642553-4096-0.jpg", id, 1764642553, true},
		{"jpegfull-" + id + "-1764642553.jpg", id, 1764642553, true},

		// Image renders key on nanoseconds and parse back to the record's
		// seconds, or Prune would call every one of them stale.
		{"thumb640-" + id + "-1764642553123456789-4096-5.jpg", id, 1764642553, true},
		{"jpegfull-" + id + "-1764642553123456789.jpg", id, 1764642553, true},

		// The hover-preview slideshow's frame cache (hoverpreview.go). This
		// is the round-trip test the item calls for: a new kind that never
		// reaches this table is invisible to Prune and never evicted.
		{"hover320-" + id + "-1764642553-4096-19.9.jpg", id, 1764642553, true},

		// The video cutter's keyframe index (internal/server/keyframes.go).
		// This is the round-trip the item's stage 1 calls for: a new kind
		// with no per-request seek timestamp, and a new extension (.json,
		// not .jpg) since the cached content is data, not an image.
		{"keyframes-" + id + "-1764642553-4096.json", id, 1764642553, true},

		// The waveform's peak array (internal/server/waveform.go). Same
		// round-trip requirement as keyframes above, plus a size parameter
		// (the bucket count) baked into the kind, mirroring an image kind's
		// max edge.
		{"wave2000-" + id + "-1764642553-4096.json", id, 1764642553, true},

		// The shape written before size joined the key. Kept parsable so
		// those entries can still be collected — being the oldest, they
		// are the ones most worth collecting.
		{"thumb640-" + id + "-1764642553-5.jpg", id, 1764642553, true},
		{"view2048-" + id + "-1764642553-0.jpg", id, 1764642553, true},

		// The historical un-suffixed form still parses.
		{"thumb-" + id + "-1764642553-5.jpg", id, 1764642553, true},
		{"view-" + id + "-1764642553-0.jpg", id, 1764642553, true},

		{"other640-" + id + "-1764642553-5.jpg", "", 0, false},      // bad kind
		{"thumb64x-" + id + "-1764642553-5.jpg", "", 0, false},      // bad size suffix
		{"640-" + id + "-1764642553-5.jpg", "", 0, false},           // no kind
		{"thumb640-nothex-1764642553-5.jpg", "", 0, false},          // bad id
		{"thumb640-" + id + "-notint-5.jpg", "", 0, false},          // bad mtime
		{"thumb640-" + id + "-1764642553-x.jpg", "", 0, false},      // bad t
		{"thumb640-" + id + "-1764642553-5.png", "", 0, false},      // not .jpg
		{"thumb640-" + id + "-1764642553-x-5.jpg", "", 0, false},    // bad size
		{"thumb640-" + id + "-1764642553-4096-x.jpg", "", 0, false}, // bad t, 5-part
		{"other640-" + id + "-1764642553-4096-5.jpg", "", 0, false}, // bad kind, 5-part
		{"jpegother-" + id + "-1764642553.jpg", "", 0, false},       // bad 3-part kind
		{"keyframes-" + id + "-1764642553-x.json", "", 0, false},    // bad size
		{"keyframes-" + id + "-1764642553.json", "", 0, false},      // missing size
		{"wave2000-" + id + "-1764642553-x.json", "", 0, false},     // bad size
		{"wavexyz-" + id + "-1764642553-4096.json", "", 0, false},   // bad wave param
		{"other-" + id + "-1764642553-4096.json", "", 0, false},     // bad kind, .json
		{".img-abcdef.jpg", "", 0, false},                           // temp file
		{"random.txt", "", 0, false},
	}
	for _, c := range cases {
		gotID, _, gotMt, ok := ParseName(c.name)
		if ok != c.wantOK || gotID != c.wantID || gotMt != c.wantMt {
			t.Errorf("ParseName(%q) = (%q, %d, %v), want (%q, %d, %v)",
				c.name, gotID, gotMt, ok, c.wantID, c.wantMt, c.wantOK)
		}
	}
}

// TestParseNameKind is the extra round-trip the item's stage 3 needs on
// top of TestParseName's id/mtime check: Prune's per-kind aging and the
// hover cap functions below all key off the returned kind string, so a
// kind that came back wrong would be silently mis-aged or mis-capped
// rather than simply unprunable.
func TestParseNameKind(t *testing.T) {
	id := db.NewID()
	cases := []struct {
		name     string
		wantKind string
	}{
		{"thumb640-" + id + "-1764642553-4096-5.jpg", "thumb640"},
		{"view3840-" + id + "-1764642553-4096-0.jpg", "view3840"},
		{"full6000-" + id + "-1764642553-4096-0.jpg", "full6000"},
		{"hover320-" + id + "-1764642553-4096-19.9.jpg", "hover320"},
		{"jpegfull-" + id + "-1764642553.jpg", "jpegfull"},
		{"keyframes-" + id + "-1764642553-4096.json", "keyframes"},
		{"wave2000-" + id + "-1764642553-4096.json", "wave2000"},
	}
	for _, c := range cases {
		_, gotKind, _, ok := ParseName(c.name)
		if !ok || gotKind != c.wantKind {
			t.Errorf("ParseName(%q) kind = (%q, %v), want (%q, true)", c.name, gotKind, ok, c.wantKind)
		}
	}
}

func TestPrune(t *testing.T) {
	store := mtest.Store(t)
	ctx := context.Background()

	// Files that still exist in the DB, at known mtimes.
	warm := db.NewID()
	cold := db.NewID()
	stale := db.NewID()
	for _, d := range []db.File{
		{ID: warm, Library: "L", Path: "warm.mp4", Mtime: 1000},
		{ID: cold, Library: "L", Path: "cold.mp4", Mtime: 2000},
		{ID: stale, Library: "L", Path: "stale.mp4", Mtime: 1000},
	} {
		if err := store.PutFile(ctx, d); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	orphan := db.NewID() // never inserted

	dir := t.TempDir()
	write := func(name string, atime time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("jpeg"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, atime, atime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	now := time.Now()
	old := now.Add(-72 * time.Hour)

	// Production-format names throughout — the five-segment shape
	// serveImage writes, since that is the one a parser gap silently
	// stopped collecting.
	keepFile := write("thumb640-"+warm+"-1000-4096-5.jpg", now)    // current + warm → kept
	coldFile := write("view3840-"+cold+"-2000-4096-0.jpg", old)    // current but cold → removed
	inspectFile := write("full6000-"+cold+"-2000-4096-0.jpg", old) // the new kind, cold → removed
	staleFile := write("thumb640-"+stale+"-999-4096-5.jpg", now)   // mtime mismatch → removed
	orphanFile := write("thumb160-"+orphan+"-500-4096-5.jpg", now) // id gone → removed
	legacyFile := write("view2048-"+orphan+"-500-0.jpg", now)      // pre-size name, id gone → removed
	fullFile := write("jpegfull-"+orphan+"-500.jpg", now)          // id gone → removed
	deadTemp := write(".img-tmpabc.jpg", old)                      // abandoned temp → removed
	liveTemp := write(".heic-inflight.jpg", now)                   // in flight → kept
	foreign := write("someone-elses-file.jpg", old)                // not ours → untouched

	res, err := Prune(ctx, store, dir, 24*time.Hour, false)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if res.Orphan != 3 || res.Stale != 1 || res.Cold != 2 || res.Temps != 1 {
		t.Fatalf("unexpected tally: %+v", res)
	}
	if res.Removed != 7 || res.Kept != 1 {
		t.Fatalf("removed %d / kept %d, want 7 / 1: %+v", res.Removed, res.Kept, res)
	}
	for _, p := range []string{keepFile, liveTemp, foreign} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("expected %s to remain: %v", filepath.Base(p), err)
		}
	}
	for _, p := range []string{coldFile, inspectFile, staleFile, orphanFile, legacyFile, fullFile, deadTemp} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed", filepath.Base(p))
		}
	}
}

func TestPruneDryRun(t *testing.T) {
	store := mtest.Store(t)
	ctx := context.Background()
	orphan := db.NewID()

	dir := t.TempDir()
	p := filepath.Join(dir, "thumb640-"+orphan+"-500-5.jpg")
	if err := os.WriteFile(p, []byte("jpeg"), 0o644); err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(dir, ".img-old.jpg")
	if err := os.WriteFile(temp, []byte("jpeg"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(temp, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	res, err := Prune(ctx, store, dir, 0, true)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if res.Removed != 2 || res.Orphan != 1 || res.Temps != 1 {
		t.Fatalf("unexpected tally: %+v", res)
	}
	for _, path := range []string{p, temp} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("dry-run must not delete %s: %v", filepath.Base(path), err)
		}
	}
}

func TestPruneMissingDir(t *testing.T) {
	store := mtest.Store(t)
	// Nothing rendered yet is not an error — the cache dir is created
	// lazily on the first render.
	res, err := Prune(context.Background(), store, filepath.Join(t.TempDir(), "nope"), time.Hour, false)
	if err != nil {
		t.Fatalf("a missing cache dir should be a no-op, got %v", err)
	}
	if res.Removed != 0 || res.Kept != 0 {
		t.Errorf("unexpected tally for a missing dir: %+v", res)
	}
}

// TestPruneHoverShorterAge is the item's stage 3 property: a hover frame
// goes cold at HoverMaxAge (14 days) even when the caller's own maxAge is
// far longer, while an ordinary thumbnail at the exact same atime is kept
// under that longer age. Both are current and warm (id and mtime match the
// database), so cold age is the only thing that can explain the split.
func TestPruneHoverShorterAge(t *testing.T) {
	store := mtest.Store(t)
	ctx := context.Background()
	warm := db.NewID()
	if err := store.PutFile(ctx, db.File{ID: warm, Library: "L", Path: "warm.mp4", Mtime: 1000}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	dir := t.TempDir()
	write := func(name string, atime time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("jpeg"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, atime, atime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Older than HoverMaxAge (14 days) but well within a 60-day maxAge.
	agedOut := time.Now().Add(-20 * 24 * time.Hour)
	hoverFile := write("hover320-"+warm+"-1000-4096-9.jpg", agedOut)
	thumbFile := write("thumb640-"+warm+"-1000-4096-5.jpg", agedOut)

	res, err := Prune(ctx, store, dir, 60*24*time.Hour, false)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if res.Cold != 1 || res.Removed != 1 || res.Kept != 1 {
		t.Fatalf("unexpected tally: %+v", res)
	}
	if _, err := os.Stat(hoverFile); !os.IsNotExist(err) {
		t.Error("expected the hover frame to be evicted at HoverMaxAge")
	}
	if _, err := os.Stat(thumbFile); err != nil {
		t.Errorf("expected the thumbnail to survive under the longer maxAge: %v", err)
	}
}

// TestPruneKeyframesLongerAge is TestPruneHoverShorterAge's mirror image: a
// keyframes entry survives at KeyframesMaxAge (90 days) even when the
// caller's own maxAge is much shorter, while an ordinary thumbnail at the
// same atime is evicted under that shorter age. The video cutter item's
// finding 3 is why: rebuilding a keyframe index can cost minutes over SMB,
// while the cached JSON itself is a few KB, so this kind should favor
// keeping it, the opposite bias from a hover frame.
func TestPruneKeyframesLongerAge(t *testing.T) {
	store := mtest.Store(t)
	ctx := context.Background()
	warm := db.NewID()
	if err := store.PutFile(ctx, db.File{ID: warm, Library: "L", Path: "warm.mp4", Mtime: 1000}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	dir := t.TempDir()
	write := func(name string, atime time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, atime, atime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Older than a 10-day maxAge but well within KeyframesMaxAge (90 days).
	agedOut := time.Now().Add(-20 * 24 * time.Hour)
	keyframesFile := write("keyframes-"+warm+"-1000-4096.json", agedOut)
	thumbFile := write("thumb640-"+warm+"-1000-4096-5.jpg", agedOut)

	res, err := Prune(ctx, store, dir, 10*24*time.Hour, false)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if res.Cold != 1 || res.Removed != 1 || res.Kept != 1 {
		t.Fatalf("unexpected tally: %+v", res)
	}
	if _, err := os.Stat(keyframesFile); err != nil {
		t.Errorf("expected the keyframe index to survive under KeyframesMaxAge: %v", err)
	}
	if _, err := os.Stat(thumbFile); !os.IsNotExist(err) {
		t.Error("expected the thumbnail to be evicted at the shorter maxAge")
	}
}

// TestPruneWaveLongerAge mirrors TestPruneKeyframesLongerAge for the
// waveform's own cache: a wave entry survives at WaveMaxAge (90 days)
// under a much shorter caller-supplied maxAge, for the same reason a
// keyframe index does — a whole-file audio decode can cost minutes over
// SMB (the enhance-subtitles item's finding 7), while the cached JSON is
// a few KB, so this kind should favor keeping it too.
func TestPruneWaveLongerAge(t *testing.T) {
	store := mtest.Store(t)
	ctx := context.Background()
	warm := db.NewID()
	if err := store.PutFile(ctx, db.File{ID: warm, Library: "L", Path: "warm.mp4", Mtime: 1000}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	dir := t.TempDir()
	write := func(name string, atime time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, atime, atime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Older than a 10-day maxAge but well within WaveMaxAge (90 days).
	agedOut := time.Now().Add(-20 * 24 * time.Hour)
	waveFile := write("wave2000-"+warm+"-1000-4096.json", agedOut)
	thumbFile := write("thumb640-"+warm+"-1000-4096-5.jpg", agedOut)

	res, err := Prune(ctx, store, dir, 10*24*time.Hour, false)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if res.Cold != 1 || res.Removed != 1 || res.Kept != 1 {
		t.Fatalf("unexpected tally: %+v", res)
	}
	if _, err := os.Stat(waveFile); err != nil {
		t.Errorf("expected the waveform entry to survive under WaveMaxAge: %v", err)
	}
	if _, err := os.Stat(thumbFile); !os.IsNotExist(err) {
		t.Error("expected the thumbnail to be evicted at the shorter maxAge")
	}
}

// TestPruneMaxAgeZeroDisablesHoverToo confirms maxAge<=0 ("disable
// age-based eviction") is one switch for every kind, hover included, not
// just for the kinds that read the passed-in maxAge directly.
func TestPruneMaxAgeZeroDisablesHoverToo(t *testing.T) {
	store := mtest.Store(t)
	ctx := context.Background()
	warm := db.NewID()
	if err := store.PutFile(ctx, db.File{ID: warm, Library: "L", Path: "warm.mp4", Mtime: 1000}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	dir := t.TempDir()
	veryOld := time.Now().Add(-365 * 24 * time.Hour)
	p := filepath.Join(dir, "hover320-"+warm+"-1000-4096-9.jpg")
	if err := os.WriteFile(p, []byte("jpeg"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, veryOld, veryOld); err != nil {
		t.Fatal(err)
	}
	res, err := Prune(ctx, store, dir, 0, false)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if res.Cold != 0 || res.Removed != 0 || res.Kept != 1 {
		t.Fatalf("expected maxAge<=0 to keep even a year-old hover frame: %+v", res)
	}
}

func TestHoverCacheBytes(t *testing.T) {
	dir := t.TempDir()
	id1, id2 := db.NewID(), db.NewID()
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("12345"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("hover320-" + id1 + "-1000-4096-9.jpg")  // 5 bytes, hover
	write("hover320-" + id2 + "-1000-4096-27.jpg") // 5 bytes, hover
	write("thumb640-" + id1 + "-1000-4096-5.jpg")  // not hover — excluded

	bytes, files, err := HoverCacheBytes(dir)
	if err != nil {
		t.Fatalf("HoverCacheBytes: %v", err)
	}
	if bytes != 10 || files != 2 {
		t.Fatalf("HoverCacheBytes = (%d, %d), want (10, 2)", bytes, files)
	}
}

func TestHoverCacheBytesMissingDir(t *testing.T) {
	bytes, files, err := HoverCacheBytes(filepath.Join(t.TempDir(), "nope"))
	if err != nil || bytes != 0 || files != 0 {
		t.Fatalf("HoverCacheBytes on a missing dir = (%d, %d, %v), want (0, 0, nil)", bytes, files, err)
	}
}

// TestEnforceHoverCap checks the LRU shape directly: under the cap nothing
// moves, and over it entries are removed coldest-atime-first only until the
// total is back at or under the cap — not further, and not newest-first.
func TestEnforceHoverCap(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, atime time.Time, size int) {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(dir, name), atime, atime); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	oldest := "hover320-" + db.NewID() + "-1000-4096-9.jpg"
	middle := "hover320-" + db.NewID() + "-1000-4096-27.jpg"
	newest := "hover320-" + db.NewID() + "-1000-4096-45.jpg"
	write(oldest, now.Add(-3*time.Hour), 10)
	write(middle, now.Add(-2*time.Hour), 10)
	write(newest, now.Add(-1*time.Hour), 10)

	// Under the cap: a no-op.
	removedBytes, removedFiles, keptBytes, keptFiles, err := EnforceHoverCap(dir, 30)
	if err != nil {
		t.Fatalf("EnforceHoverCap: %v", err)
	}
	if removedBytes != 0 || removedFiles != 0 || keptBytes != 30 || keptFiles != 3 {
		t.Fatalf("under cap: got (%d,%d,%d,%d), want (0,0,30,3)", removedBytes, removedFiles, keptBytes, keptFiles)
	}

	// Over the cap by one file's worth: only the oldest goes.
	removedBytes, removedFiles, keptBytes, keptFiles, err = EnforceHoverCap(dir, 25)
	if err != nil {
		t.Fatalf("EnforceHoverCap: %v", err)
	}
	if removedBytes != 10 || removedFiles != 1 || keptBytes != 20 || keptFiles != 2 {
		t.Fatalf("over cap: got (%d,%d,%d,%d), want (10,1,20,2)", removedBytes, removedFiles, keptBytes, keptFiles)
	}
	if _, err := os.Stat(filepath.Join(dir, oldest)); !os.IsNotExist(err) {
		t.Error("expected the oldest entry to be evicted first")
	}
	for _, name := range []string{middle, newest} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("expected %s to survive: %v", name, err)
		}
	}
}

func TestClearHoverCache(t *testing.T) {
	dir := t.TempDir()
	inLib, otherLib := db.NewID(), db.NewID()
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	inLibFile := "hover320-" + inLib + "-1000-4096-9.jpg"
	otherLibFile := "hover320-" + otherLib + "-1000-4096-9.jpg"
	thumbFile := "thumb640-" + inLib + "-1000-4096-5.jpg"
	write(inLibFile)
	write(otherLibFile)
	write(thumbFile)

	// Per-library: only the given library's hover frame goes.
	removed, removedBytes, err := ClearHoverCache(dir, map[string]struct{}{inLib: {}})
	if err != nil {
		t.Fatalf("ClearHoverCache: %v", err)
	}
	if removed != 1 || removedBytes != 1 {
		t.Fatalf("ClearHoverCache(scoped) = (%d, %d), want (1, 1)", removed, removedBytes)
	}
	if _, err := os.Stat(filepath.Join(dir, inLibFile)); !os.IsNotExist(err) {
		t.Error("expected the in-library hover frame to be removed")
	}
	for _, name := range []string{otherLibFile, thumbFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("expected %s to survive a scoped clear: %v", name, err)
		}
	}

	// Global: nil clears every remaining hover entry, but not other kinds.
	removed, removedBytes, err = ClearHoverCache(dir, nil)
	if err != nil {
		t.Fatalf("ClearHoverCache: %v", err)
	}
	if removed != 1 || removedBytes != 1 {
		t.Fatalf("ClearHoverCache(global) = (%d, %d), want (1, 1)", removed, removedBytes)
	}
	if _, err := os.Stat(filepath.Join(dir, otherLibFile)); !os.IsNotExist(err) {
		t.Error("expected the other library's hover frame to be removed by the global clear")
	}
	if _, err := os.Stat(filepath.Join(dir, thumbFile)); err != nil {
		t.Errorf("expected the thumbnail (not a hover kind) to survive: %v", err)
	}
}
