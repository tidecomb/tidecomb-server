package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func mkProfile(t *testing.T, s *Store, name string) *EncodingProfile {
	t.Helper()
	p := &EncodingProfile{Name: name, CreatedAt: 1, UpdatedAt: 1}
	if err := s.CreateEncodingProfile(context.Background(), p); err != nil {
		t.Fatalf("create encoding profile %q: %v", name, err)
	}
	return p
}

// clearSeededEncodingProfiles removes every profile seedEncodingProfilesOnce
// wrote on openTest's fresh database (see ensureSchema) and clears the
// default it pointed at — simulating "a user deleted the seeded profiles",
// a supported state (decision 5 of the encode UI overhaul tracker item:
// they are ordinary, deletable rows, not self-healing) — so a test that
// wants to assert on an empty/exact profile list is not tripped up by the
// four the database already carries by the time openTest returns it.
func clearSeededEncodingProfiles(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	got, err := s.ListEncodingProfiles(ctx)
	if err != nil {
		t.Fatalf("listing seeded profiles: %v", err)
	}
	for _, p := range got {
		if err := s.DeleteEncodingProfile(ctx, p.ID); err != nil {
			t.Fatalf("deleting seeded profile %q: %v", p.Name, err)
		}
	}
	if err := s.SetDefaultEncodingProfile(ctx, ""); err != nil {
		t.Fatalf("clearing seeded default: %v", err)
	}
}

func TestEncodingProfileCRUD(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	p := mkProfile(t, s, "Archive")
	if p.ID == "" {
		t.Fatal("expected a minted id")
	}
	got, err := s.GetEncodingProfile(ctx, p.ID)
	if err != nil || got.Name != "Archive" || got.CRF != 0 || got.AudioBitrate != "" {
		t.Fatalf("get: %v %+v", err, got)
	}

	got.Name = "Archive (h265)"
	got.CRF = 22
	got.AudioBitrate = "256k"
	got.UpdatedAt = 2
	if err := s.SaveEncodingProfile(ctx, got); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, _ = s.GetEncodingProfile(ctx, p.ID)
	if got.Name != "Archive (h265)" || got.CRF != 22 || got.AudioBitrate != "256k" || got.UpdatedAt != 2 {
		t.Fatalf("after save: %+v", got)
	}

	if err := s.DeleteEncodingProfile(ctx, p.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.GetEncodingProfile(ctx, p.ID); err == nil {
		t.Fatal("expected profile gone after delete")
	}
}

func TestEncodingProfileNameUniqueServerWide(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	mkProfile(t, s, "Archive")

	// Unlike a collection, a profile's name is unique server-wide, not per
	// owner — there is no owner at all.
	dup := &EncodingProfile{Name: "Archive", CreatedAt: 1, UpdatedAt: 1}
	if err := s.CreateEncodingProfile(ctx, dup); !errors.Is(err, ErrDuplicateProfileName) {
		t.Fatalf("dup name: got %v, want ErrDuplicateProfileName", err)
	}

	other := mkProfile(t, s, "Other")
	other.Name = "Archive"
	if err := s.SaveEncodingProfile(ctx, other); !errors.Is(err, ErrDuplicateProfileName) {
		t.Fatalf("rename collision: got %v, want ErrDuplicateProfileName", err)
	}
}

func TestListEncodingProfilesOrderedByName(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	clearSeededEncodingProfiles(t, s)

	mkProfile(t, s, "Zebra")
	mkProfile(t, s, "Archive")
	mkProfile(t, s, "Mobile")

	got, err := s.ListEncodingProfiles(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 3 || got[0].Name != "Archive" || got[1].Name != "Mobile" || got[2].Name != "Zebra" {
		t.Fatalf("unexpected order: %+v", got)
	}
}

// TestEncodingProfilesSeededOnFreshDB is the encode UI overhaul tracker
// item's own stage 1 verification: the four built-in profiles exist,
// exactly once, on a database that has never been opened before, and
// default_encoding_profile points at "H.265 (medium)".
func TestEncodingProfilesSeededOnFreshDB(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	got, err := s.ListEncodingProfiles(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	want := map[string]struct {
		codec string
		crf   int
		audio string
	}{
		// audio follows the tier word in the name (high/medium/low ->
		// 192k/160k/128k), not the codec — "H.264 (medium)" shares
		// "H.265 (medium)"'s 160k the same way it coincidentally shares
		// "H.265 (high)"'s CRF of 24.
		"H.265 (high)":   {"h265", 24, "192k"},
		"H.265 (medium)": {"h265", 28, "160k"},
		"H.265 (low)":    {"h265", 32, "128k"},
		"H.264 (medium)": {"h264", 24, "160k"},
	}
	if len(got) != len(want) {
		t.Fatalf("seeded profiles = %+v, want exactly the four built-ins", got)
	}
	var mediumID string
	for _, p := range got {
		w, ok := want[p.Name]
		if !ok {
			t.Errorf("unexpected seeded profile %q", p.Name)
			continue
		}
		if p.Codec != w.codec || p.CRF != w.crf || p.AudioBitrate != w.audio {
			t.Errorf("profile %q = codec:%q crf:%d audio:%q, want codec:%q crf:%d audio:%q",
				p.Name, p.Codec, p.CRF, p.AudioBitrate, w.codec, w.crf, w.audio)
		}
		if p.Name == "H.265 (medium)" {
			mediumID = p.ID
		}
	}
	if v, err := s.DefaultEncodingProfile(ctx); err != nil || v != mediumID {
		t.Fatalf("default_encoding_profile = %q, %v, want %q (H.265 (medium)'s id)", v, err, mediumID)
	}
	if v, err := s.Setting(ctx, SettingEncodingProfilesSeeded); err != nil || v != "1" {
		t.Fatalf("seeded marker = %q, %v, want \"1\"", v, err)
	}
}

// TestEncodingProfilesNotResurrectedAfterDelete confirms decision 5's
// "not self-healing": deleting the seeded profiles (and repointing the
// default elsewhere) must survive a restart — a naive row-count check
// would resurrect them the moment the table goes back to empty.
func TestEncodingProfilesNotResurrectedAfterDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seeded.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	clearSeededEncodingProfiles(t, s) // deletes the four seeded rows
	kept := mkProfile(t, s, "Keep me")
	if err := s.SetDefaultEncodingProfile(ctx, kept.ID); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path) // simulates a server restart against the same db
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	got, err := s2.ListEncodingProfiles(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 1 || got[0].ID != kept.ID {
		t.Fatalf("profiles after restart = %+v, want only the user's own %q — seeding must not resurrect deleted rows", got, kept.Name)
	}
	if v, err := s2.DefaultEncodingProfile(context.Background()); err != nil || v != kept.ID {
		t.Fatalf("default after restart = %q, %v, want %q — the user's repointed default must not be reset", v, err, kept.ID)
	}
}

// TestMigrateEncodingProfileQualityToCRF confirms a profile stored under
// the old low/medium/high shape resolves to its actual historical CRF
// (never the new seeded baseline numbers) after the one-time migration —
// reproducing the pre-encode-UI-overhaul table shape directly, the same
// technique TestLibraryColumnMigrations uses for the libraries table's own
// convert_mov drop.
func TestMigrateEncodingProfileQualityToCRF(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prequality-profiles.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Also removes the seeded marker Open already wrote above, so this
	// simulates a genuinely pre-existing database — one from before the
	// encode UI overhaul shipped, which predates that marker entirely and
	// so must both migrate its own rows and receive the four seeded ones.
	if _, err := s.DB().ExecContext(ctx, `
		DROP TABLE encoding_profiles;
		CREATE TABLE encoding_profiles (
		  id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE,
		  codec TEXT NOT NULL DEFAULT '', quality TEXT NOT NULL DEFAULT '',
		  audio_bitrate TEXT NOT NULL DEFAULT '',
		  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
		INSERT INTO encoding_profiles(id, name, codec, quality, audio_bitrate, created_at, updated_at)
		  VALUES('p1','Old H265 High','h265','high','128k',1,1),
		         ('p2','Old H264 Low','h264','low','128k',1,1),
		         ('p3','Old default codec+quality','','','128k',1,1);
		DELETE FROM settings WHERE key = 'encoding_profiles_seeded';`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	ctx = context.Background()

	if hasColumn(t, s2, "encoding_profiles", "quality") {
		t.Error("quality should have been dropped by the migration")
	}

	cases := []struct {
		id      string
		wantCRF int
	}{
		{"p1", 22}, // h265 high
		{"p2", 28}, // h264 low
		{"p3", 28}, // '' resolves like h265 medium
	}
	for _, c := range cases {
		got, err := s2.GetEncodingProfile(ctx, c.id)
		if err != nil {
			t.Fatalf("get %s: %v", c.id, err)
		}
		if got.CRF != c.wantCRF {
			t.Errorf("profile %s CRF = %d, want %d (its actual historical value)", c.id, got.CRF, c.wantCRF)
		}
	}

	// The seeding marker was unset on this pre-existing database, so the
	// four built-ins are seeded alongside the migrated rows in the same
	// open — not a competing concern, just the two one-time upgrades this
	// database happens to need at once.
	all, err := s2.ListEncodingProfiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 7 {
		t.Fatalf("profiles after migration+seed = %d, want 7 (3 migrated + 4 seeded): %+v", len(all), all)
	}
}

func TestDefaultEncodingProfileSetting(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	clearSeededEncodingProfiles(t, s)

	if v, err := s.DefaultEncodingProfile(ctx); err != nil || v != "" {
		t.Fatalf("unset default: %v %q", err, v)
	}
	p := mkProfile(t, s, "Archive")
	if err := s.SetDefaultEncodingProfile(ctx, p.ID); err != nil {
		t.Fatalf("set: %v", err)
	}
	if v, err := s.DefaultEncodingProfile(ctx); err != nil || v != p.ID {
		t.Fatalf("get after set: %v %q, want %q", err, v, p.ID)
	}
	if err := s.SetDefaultEncodingProfile(ctx, ""); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if v, err := s.DefaultEncodingProfile(ctx); err != nil || v != "" {
		t.Fatalf("get after clear: %v %q", err, v)
	}
}
