package db

import (
	"context"
	"path/filepath"
	"regexp"
	"testing"
)

var settingsHexID24 = regexp.MustCompile(`^[0-9a-f]{24}$`)

// TestServerIDStable is the regression test for the property everything
// downstream in the tracker item's multi-server work depends on: a server's
// id is minted once, on first read, and never changes — across repeated
// reads in one process, across a restart (a fresh Open at the same path),
// and across a PRAGMA user_version bump, because settings is a control-plane
// table and reshapeDerived only ever touches the scan-derived half.
func TestServerIDStable(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tc-test.db")

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.ServerID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !settingsHexID24.MatchString(id) {
		t.Errorf("ServerID = %q, want 24 lowercase hex characters", id)
	}

	// Reading again in the same process must return the same value, not
	// mint a second one.
	again, err := s.ServerID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if again != id {
		t.Errorf("ServerID changed within one process: %q then %q", id, again)
	}

	// A stale PRAGMA user_version forces ensureSchema to reshape the derived
	// index on the next Open — settings must come through untouched, the
	// same guarantee every other control-plane table (libraries, users)
	// already relies on.
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version = 0"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	afterBump, err := s2.ServerID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if afterBump != id {
		t.Errorf("ServerID after a restart + schema reshape = %q, want the original %q", afterBump, id)
	}
}

// TestServerName covers the one setting in this file whose built-in default
// is not a fixed value: unset reads back as "", leaving the host-name
// fallback to the caller (see ServerName's doc comment), and an override
// round-trips and clears back to "" rather than to some other sentinel.
func TestServerName(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	name, err := s.ServerName(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if name != "" {
		t.Errorf("ServerName (unset) = %q, want \"\" so the caller applies its own host-name fallback", name)
	}

	if err := s.SetServerName(ctx, "Mike's Studio"); err != nil {
		t.Fatal(err)
	}
	if name, err := s.ServerName(ctx); err != nil || name != "Mike's Studio" {
		t.Errorf("ServerName after SetServerName = %q, %v, want %q, nil", name, err, "Mike's Studio")
	}

	if err := s.SetServerName(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if name, err := s.ServerName(ctx); err != nil || name != "" {
		t.Errorf("ServerName after clearing = %q, %v, want \"\", nil", name, err)
	}
}

// TestHoverCacheMaxBytes checks the same default/override/clear shape as
// every other narrow-only-or-defaulted numeric setting: unset reads back
// as the built-in default, an override round-trips, and clearing (n <= 0)
// returns to the default rather than to zero or an error.
func TestHoverCacheMaxBytes(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if got := s.HoverCacheMaxBytes(ctx); got != DefaultHoverCacheMaxBytes {
		t.Errorf("HoverCacheMaxBytes (unset) = %d, want the default %d", got, DefaultHoverCacheMaxBytes)
	}

	const override = 5 << 30 // 5 GiB
	if err := s.SetHoverCacheMaxBytes(ctx, override); err != nil {
		t.Fatal(err)
	}
	if got := s.HoverCacheMaxBytes(ctx); got != override {
		t.Errorf("HoverCacheMaxBytes after override = %d, want %d", got, override)
	}

	if err := s.SetHoverCacheMaxBytes(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if got := s.HoverCacheMaxBytes(ctx); got != DefaultHoverCacheMaxBytes {
		t.Errorf("HoverCacheMaxBytes after clearing = %d, want the default %d", got, DefaultHoverCacheMaxBytes)
	}

	// A negative value is nonsense for a byte ceiling; it must fail towards
	// the safe default rather than towards "no cap".
	if err := s.SetHoverCacheMaxBytes(ctx, -1); err != nil {
		t.Fatal(err)
	}
	if got := s.HoverCacheMaxBytes(ctx); got != DefaultHoverCacheMaxBytes {
		t.Errorf("HoverCacheMaxBytes after a negative set = %d, want the default %d", got, DefaultHoverCacheMaxBytes)
	}
}

// TestHoverCacheStats mirrors ThumbCacheStats' own "never measured reads as
// all-zero" convention and its plain round trip, kept as a separate
// key-triplet so the hover breakout can never overwrite the combined
// thumbnail-cache figures.
func TestHoverCacheStats(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if bytes, files, measured := s.HoverCacheStats(ctx); bytes != 0 || files != 0 || measured != 0 {
		t.Errorf("HoverCacheStats (never measured) = (%d, %d, %d), want all zero", bytes, files, measured)
	}

	if err := s.SetHoverCacheStats(ctx, 123456, 42, 1700000000); err != nil {
		t.Fatal(err)
	}
	bytes, files, measured := s.HoverCacheStats(ctx)
	if bytes != 123456 || files != 42 || measured != 1700000000 {
		t.Errorf("HoverCacheStats after Set = (%d, %d, %d), want (123456, 42, 1700000000)", bytes, files, measured)
	}
	// ThumbCacheStats must read back unaffected — the two are meant to
	// coexist, not alias the same rows.
	if tb, tf, tm := s.ThumbCacheStats(ctx); tb != 0 || tf != 0 || tm != 0 {
		t.Errorf("ThumbCacheStats leaked hover values: (%d, %d, %d), want all zero", tb, tf, tm)
	}
}

// openTestStore is a local stand-in for mtest.Store: this package cannot
// import internal/mtest, which itself imports internal/db.
func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "tc-test.db"))
	if err != nil {
		t.Fatalf("opening test store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
