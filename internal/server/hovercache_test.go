package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// hoverCacheTestServer builds a server over an empty thumbDir with no
// libraries — the cap/clear/seed logic in hovercache.go operates purely on
// the cache directory and the settings store, so these tests write cache
// file names directly rather than rendering real frames (no ffmpeg needed).
func hoverCacheTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	s := mtest.Store(t)
	thumbDir := t.TempDir()
	srv, _ := newServer(Options{Store: s, Token: "secret", ThumbDir: thumbDir,
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { srv.Close() })
	return srv, thumbDir
}

// writeHoverFile drops a hover-kind cache file into dir with the given
// size and atime, returning its base name.
func writeHoverFile(t *testing.T, dir, id string, size int, atime time.Time) string {
	t.Helper()
	name := "hover320-" + id + "-1000-4096-9.jpg"
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, atime, atime); err != nil {
		t.Fatal(err)
	}
	return name
}

// awaitHoverSweep polls until any in-flight async cap sweep has finished,
// the same deadline+poll idiom convert_test.go's awaitConvert uses.
func awaitHoverSweep(t *testing.T, srv *Server) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for srv.hoverSweeping.Load() {
		if time.Now().After(deadline) {
			t.Fatal("hover cap sweep did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Under the cap, maybeEnforceHoverCap must not touch the directory at all.
func TestMaybeEnforceHoverCapUnderCap(t *testing.T) {
	srv, thumbDir := hoverCacheTestServer(t)
	ctx := context.Background()
	if err := srv.store.SetHoverCacheMaxBytes(ctx, 1<<20); err != nil {
		t.Fatal(err)
	}
	name := writeHoverFile(t, thumbDir, db.NewID(), 100, time.Now())

	srv.maybeEnforceHoverCap(100)
	awaitHoverSweep(t, srv)

	if srv.hoverSweeping.Load() {
		t.Fatal("sweep should not still be running")
	}
	if _, err := os.Stat(filepath.Join(thumbDir, name)); err != nil {
		t.Errorf("file should survive under the cap: %v", err)
	}
}

// Over the cap, the coldest entry goes and the in-memory counter and the
// persisted stats both converge to what is actually left on disk.
func TestMaybeEnforceHoverCapOverCap(t *testing.T) {
	srv, thumbDir := hoverCacheTestServer(t)
	ctx := context.Background()
	if err := srv.store.SetHoverCacheMaxBytes(ctx, 150); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	oldID, newID := db.NewID(), db.NewID()
	oldName := writeHoverFile(t, thumbDir, oldID, 100, now.Add(-time.Hour))
	newName := writeHoverFile(t, thumbDir, newID, 100, now)
	// Seed the counter as if these two had already been accounted for, then
	// report a third write that crosses the 150-byte cap.
	srv.hoverCacheBytes.Store(200)

	srv.maybeEnforceHoverCap(0)
	awaitHoverSweep(t, srv)

	if _, err := os.Stat(filepath.Join(thumbDir, oldName)); !os.IsNotExist(err) {
		t.Error("expected the older entry to be evicted")
	}
	if _, err := os.Stat(filepath.Join(thumbDir, newName)); err != nil {
		t.Errorf("expected the newer entry to survive: %v", err)
	}
	if got := srv.hoverCacheBytes.Load(); got != 100 {
		t.Errorf("hoverCacheBytes after sweep = %d, want 100", got)
	}
	bytes, files, measured := srv.store.HoverCacheStats(ctx)
	if bytes != 100 || files != 1 || measured == 0 {
		t.Errorf("HoverCacheStats after sweep = (%d, %d, %d), want (100, 1, nonzero)", bytes, files, measured)
	}
}

// seedHoverCacheBytes must both measure what is already on disk and,
// self-healingly, enforce a cap the operator lowered while the server was
// stopped — the same convergence property the weekly job provides, applied
// at startup instead of waiting a week.
func TestSeedHoverCacheBytesSelfHeals(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	// Below the combined 200 bytes on disk, but above what evicting only the
	// older of the two entries leaves behind (100), so the newer one alone
	// should survive.
	if err := s.SetHoverCacheMaxBytes(ctx, 150); err != nil {
		t.Fatal(err)
	}
	thumbDir := t.TempDir()
	now := time.Now()
	oldID, newID := db.NewID(), db.NewID()
	writeHoverFile(t, thumbDir, oldID, 100, now.Add(-time.Hour))
	newName := writeHoverFile(t, thumbDir, newID, 100, now)

	srv, _ := newServer(Options{Store: s, Token: "secret", ThumbDir: thumbDir,
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { srv.Close() })
	awaitHoverSweep(t, srv)

	entries, err := os.ReadDir(thumbDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != newName {
		t.Fatalf("after startup self-heal, dir = %v, want only %q", entries, newName)
	}
}

func TestHandleHoverCacheClearGlobal(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t)
	otherID := db.NewID()
	inLib := writeHoverFile(t, srv.thumbDir, alphaID, 10, time.Now())
	orphaned := writeHoverFile(t, srv.thumbDir, otherID, 10, time.Now())

	w := request(t, h, "DELETE", "/api/hoverpreview/cache", "secret")
	if w.Code != 200 {
		t.Fatalf("DELETE /api/hoverpreview/cache: status = %d: %s", w.Code, w.Body.String())
	}
	for _, name := range []string{inLib, orphaned} {
		if _, err := os.Stat(filepath.Join(srv.thumbDir, name)); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed by the global clear", name)
		}
	}
}

func TestHandleHoverCacheClearLibrary(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t)
	otherID := db.NewID() // not a file in any library
	inLib := writeHoverFile(t, srv.thumbDir, alphaID, 10, time.Now())
	notInLib := writeHoverFile(t, srv.thumbDir, otherID, 10, time.Now())

	w := request(t, h, "DELETE", "/api/libraries/clips/hoverpreview/cache", "secret")
	if w.Code != 200 {
		t.Fatalf("DELETE .../hoverpreview/cache: status = %d: %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(srv.thumbDir, inLib)); !os.IsNotExist(err) {
		t.Error("expected the library's own hover frame to be removed")
	}
	if _, err := os.Stat(filepath.Join(srv.thumbDir, notInLib)); err != nil {
		t.Errorf("expected a frame belonging to no file in this library to survive: %v", err)
	}
}

func TestHandleHoverCacheClearLibraryUnknown404s(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	w := request(t, h, "DELETE", "/api/libraries/nope/hoverpreview/cache", "secret")
	if w.Code != 404 {
		t.Errorf("unknown library: status = %d, want 404", w.Code)
	}
}
