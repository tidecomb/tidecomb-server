package db

import (
	"context"
	"slices"
	"strconv"
	"strings"
)

// Online artwork lookup settings (TC-0228). All three are set by a global
// admin on PATCH /api/setup, beside the Setup downloads switch, and read by
// every lookup route through the server's gate.
const (
	// SettingArtworkLookupEnabled is "1" once a global admin has turned
	// online artwork lookup on. Unset means off, and off is the shipped
	// state: until then the server sends nothing to any catalog, whoever
	// asks. Like SettingSetupDownloadsEnabled it has no flag ceiling, for
	// the same reason: it is the choice itself, and its default is the safe
	// direction.
	SettingArtworkLookupEnabled = "artwork_lookup_enabled"

	// SettingArtworkLookupFill is the ceiling on which fields a lookup may
	// fill (ArtworkFillFields), as a comma list in that order. Unset means
	// all of them. A run may narrow it, never widen it. An admin who allows
	// none stores artworkFillNone, so that "never set" (all) and "set to
	// nothing" stay distinct.
	SettingArtworkLookupFill = "artwork_lookup_fill"

	// SettingArtworkLookupKeepDays is how many days a lookup result row is
	// kept for a decision before it expires (TC-0228 Revision §5). Unset or
	// out of range means DefaultArtworkLookupKeepDays.
	SettingArtworkLookupKeepDays = "artwork_lookup_keep_days"
)

// ArtworkFillFields are the fields an artwork lookup may fill besides the
// picture, in the order they are stored and reported: the album name, the
// genre and the date (as a year), each only when the file's value is missing
// or a placeholder, and "ids", the release's catalog ids written into their
// own tags. Title, artist, album artist, track, comment, rating and keywords
// are never among them.
var ArtworkFillFields = []string{"album", "genre", "date", "ids"}

// artworkFillNone is the stored form of an empty fill list.
const artworkFillNone = "none"

// Lookup result retention bounds (TC-0228 Revision §5): a week covers a
// weekly reboot and a weekend away; 90 days is the most a decision should
// wait.
const (
	DefaultArtworkLookupKeepDays = 7
	MinArtworkLookupKeepDays     = 1
	MaxArtworkLookupKeepDays     = 90
)

// ArtworkLookupEnabled reports whether a global admin has turned online
// artwork lookup on. False if the setting cannot be read: this switch
// decides whether the server sends anything to a catalog, so a database
// hiccup fails towards silence, as SetupDownloadsEnabled does.
func (s *Store) ArtworkLookupEnabled(ctx context.Context) bool {
	v, err := s.Setting(ctx, SettingArtworkLookupEnabled)
	return err == nil && v == "1"
}

// SetArtworkLookupEnabled stores the admin's choice. Off is written as "0"
// rather than deleted, so "turned off" and "never touched" read the same.
func (s *Store) SetArtworkLookupEnabled(ctx context.Context, on bool) error {
	v := "0"
	if on {
		v = "1"
	}
	return s.SetSetting(ctx, SettingArtworkLookupEnabled, v)
}

// ArtworkLookupFill returns the fields lookups may fill, in
// ArtworkFillFields order. Unset means all of them. If the setting cannot be
// read it returns none: a database hiccup may narrow what a lookup writes,
// never widen it. Unknown names in a stored value are ignored.
func (s *Store) ArtworkLookupFill(ctx context.Context) []string {
	v, err := s.Setting(ctx, SettingArtworkLookupFill)
	if err != nil {
		return []string{}
	}
	if v == "" {
		return slices.Clone(ArtworkFillFields)
	}
	stored := strings.Split(v, ",")
	out := []string{}
	for _, f := range ArtworkFillFields {
		if slices.Contains(stored, f) {
			out = append(out, f)
		}
	}
	return out
}

// SetArtworkLookupFill stores the fill ceiling. The caller validates the
// names (every one must be in ArtworkFillFields); they are stored in
// ArtworkFillFields order, deduplicated, and an empty list as "none".
func (s *Store) SetArtworkLookupFill(ctx context.Context, fields []string) error {
	var keep []string
	for _, f := range ArtworkFillFields {
		if slices.Contains(fields, f) {
			keep = append(keep, f)
		}
	}
	v := strings.Join(keep, ",")
	if v == "" {
		v = artworkFillNone
	}
	return s.SetSetting(ctx, SettingArtworkLookupFill, v)
}

// ArtworkLookupKeepDays is how many days a lookup result is kept. Unset,
// unreadable or out of range reads as DefaultArtworkLookupKeepDays.
func (s *Store) ArtworkLookupKeepDays(ctx context.Context) int {
	v, err := s.Setting(ctx, SettingArtworkLookupKeepDays)
	if err != nil || v == "" {
		return DefaultArtworkLookupKeepDays
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < MinArtworkLookupKeepDays || n > MaxArtworkLookupKeepDays {
		return DefaultArtworkLookupKeepDays
	}
	return n
}

// SetArtworkLookupKeepDays stores the retention. The caller validates the
// range (MinArtworkLookupKeepDays..MaxArtworkLookupKeepDays).
func (s *Store) SetArtworkLookupKeepDays(ctx context.Context, days int) error {
	return s.SetSetting(ctx, SettingArtworkLookupKeepDays, strconv.Itoa(days))
}
