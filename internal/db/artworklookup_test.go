package db

import (
	"context"
	"slices"
	"testing"
)

func TestArtworkLookupSettings(t *testing.T) {
	ctx := context.Background()
	s := tempStore(t)

	// The shipped state: off, every field allowed, a week.
	if s.ArtworkLookupEnabled(ctx) {
		t.Error("enabled on a fresh store")
	}
	if got := s.ArtworkLookupFill(ctx); !slices.Equal(got, ArtworkFillFields) {
		t.Errorf("default fill = %v, want %v", got, ArtworkFillFields)
	}
	if got := s.ArtworkLookupKeepDays(ctx); got != DefaultArtworkLookupKeepDays {
		t.Errorf("default keep days = %d", got)
	}

	if err := s.SetArtworkLookupEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if !s.ArtworkLookupEnabled(ctx) {
		t.Error("switch did not turn on")
	}
	if err := s.SetArtworkLookupEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	if s.ArtworkLookupEnabled(ctx) {
		t.Error("switch did not turn off")
	}

	// Stored in canonical order, deduplicated.
	if err := s.SetArtworkLookupFill(ctx, []string{"date", "album", "date"}); err != nil {
		t.Fatal(err)
	}
	if got := s.ArtworkLookupFill(ctx); !slices.Equal(got, []string{"album", "date"}) {
		t.Errorf("fill = %v", got)
	}
	// None is distinct from never set.
	if err := s.SetArtworkLookupFill(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := s.ArtworkLookupFill(ctx); got == nil || len(got) != 0 {
		t.Errorf("empty fill read back as %v, want []", got)
	}
	// Unknown stored names are ignored, never passed on.
	if err := s.SetSetting(ctx, SettingArtworkLookupFill, "genre,comment"); err != nil {
		t.Fatal(err)
	}
	if got := s.ArtworkLookupFill(ctx); !slices.Equal(got, []string{"genre"}) {
		t.Errorf("fill with unknown name = %v", got)
	}

	if err := s.SetArtworkLookupKeepDays(ctx, 30); err != nil {
		t.Fatal(err)
	}
	if got := s.ArtworkLookupKeepDays(ctx); got != 30 {
		t.Errorf("keep days = %d", got)
	}
	for _, bad := range []string{"0", "91", "x"} {
		if err := s.SetSetting(ctx, SettingArtworkLookupKeepDays, bad); err != nil {
			t.Fatal(err)
		}
		if got := s.ArtworkLookupKeepDays(ctx); got != DefaultArtworkLookupKeepDays {
			t.Errorf("stored %q read as %d, want the default", bad, got)
		}
	}
}
