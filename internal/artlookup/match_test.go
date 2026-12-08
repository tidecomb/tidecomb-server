package artlookup

import "testing"

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"The Beatles":         "beatles",
		"  Beyoncé ":          "beyonce",
		"Simon & Garfunkel":   "simon and garfunkel",
		"AC/DC":               "ac dc",
		"Sigur Rós – Takk...": "sigur ros takk",
	}
	for in, want := range cases {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStripEdition(t *testing.T) {
	cases := map[string]string{
		"Album (Remastered 2009) [Deluxe]":          "Album",
		"Album - 2011 Remaster":                     "Album",
		"Album - Live in Paris":                     "Album - Live in Paris",
		"(What's the Story) Morning Glory?":         "(What's the Story) Morning Glory?",
		"(Untitled)":                                "(Untitled)",
		"Album - Deluxe ScoreEdition (Bonus Track)": "Album",
	}
	for in, want := range cases {
		if got := StripEdition(in); got != want {
			t.Errorf("StripEdition(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAlbumTiers(t *testing.T) {
	if s := ScoreAlbum("The Band", "First Album", "Band", "first album"); s != ScoreExact {
		t.Errorf("exact after normalize = %v", s)
	}
	if s := ScoreAlbum("Band", "First Album", "Band", "First Album (Remastered)"); s != ScoreEdition {
		t.Errorf("edition = %v", s)
	}
	if s := ScoreAlbum("Band", "First Album", "Other Band", "First Album"); TierExact.Accepts(s) {
		t.Errorf("different artist must not be accepted, got %v", s)
	}
	if s := ScoreAlbum("Band", "First Album", "Band", "Second Album"); TierExact.Accepts(s) {
		t.Errorf("different album must not be accepted, got %v", s)
	}
	if s := ScoreAlbum("Various Artists", "Summer Hits", "Various Artists", "Summer Hits"); s != ScoreExact {
		t.Errorf("compilation exact = %v", s)
	}
	if s := ScoreAlbum("Various Artists", "Summer Hits", "Some Singer", "Summer Hits"); TierExact.Accepts(s) {
		t.Errorf("compilation vs one artist's album must not be accepted, got %v", s)
	}
}

func TestTrack(t *testing.T) {
	if s := ScoreTrack("Singer", "Song", "Singer", "Song", true); s != ScoreSingle {
		t.Errorf("own release = %v", s)
	}
	if s := ScoreTrack("Singer", "Song", "Singer", "Song", false); s != ScoreLoose {
		t.Errorf("compilation = %v", s)
	}
	if s := ScoreTrack("Singer", "Song", "Singer", "Other", true); s >= ScoreSingle {
		t.Errorf("other song = %v", s)
	}
}

func TestIsPlaceholder(t *testing.T) {
	for _, s := range []string{"", "Unknown Album", "[Unknown Album]", "<unknown>", "Unknown Artist", "  unknown  "} {
		if !IsPlaceholder(s) {
			t.Errorf("%q should be a placeholder", s)
		}
	}
	for _, s := range []string{"Untitled", "Unknown Pleasures", "The Unknown"} {
		if IsPlaceholder(s) {
			t.Errorf("%q is a real name", s)
		}
	}
}

func TestCleanAlbum(t *testing.T) {
	cases := map[string]string{
		"Sports Car - Single":                           "Sports Car",
		"Hits - EP":                                     "Hits",
		"So Close To What (Deluxe ScoreEdition)":        "So Close To What",
		"Song (feat. Someone Else) - Single":            "Song",
		"Album [Remastered 2011]":                       "Album",
		"Track - Extended Remix":                        "Track",
		"Live in Paris":                                 "Live in Paris",
		"Album - Live at the Hall":                      "Album - Live at the Hall",
		"(What's the Story) Morning Glory?":             "(What's the Story) Morning Glory?",
		"(Deluxe)":                                      "(Deluxe)",
		"Name - ScoreSingle (Radio Edit) [feat. A & B]": "Name",
	}
	for in, want := range cases {
		if got := CleanAlbum(in); got != want {
			t.Errorf("CleanAlbum(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReleaseKind(t *testing.T) {
	if k := ReleaseKind("X - Single", "", "A"); k != KindSingle {
		t.Error(k)
	}
	if k := ReleaseKind("X - EP", "A", "A"); k != KindEP {
		t.Error(k)
	}
	if k := ReleaseKind("Hits 2024", "Various Artists", "A"); k != KindCompilation {
		t.Error(k)
	}
	if k := ReleaseKind("X", "", "A"); k != KindAlbum {
		t.Error(k)
	}
}

// The tier table of TC-0228 Revision §2.
func TestTiers(t *testing.T) {
	cases := []struct {
		score                         float64
		exact, compilation, best, ask bool
	}{
		{ScoreExact, true, true, true, false},
		{ScoreEdition, true, true, true, false},
		{ScoreSingle, true, true, true, false},
		{0.90, false, true, true, false}, // 0.90 and 0.95 differ only here, and nothing scores 0.90 today
		{ScoreLoose, false, true, true, false},
		{0.84, false, false, true, false},
		{BestFloor, false, false, true, false},
		{0.49, false, false, false, false},
		{0, false, false, false, false},
	}
	for _, c := range cases {
		for tier, want := range map[Tier]bool{TierExact: c.exact, TierCompilation: c.compilation, TierBest: c.best, TierAsk: c.ask} {
			if got := tier.Accepts(c.score); got != want {
				t.Errorf("%s.Accepts(%v) = %v, want %v", tier, c.score, got, want)
			}
		}
	}
	for _, s := range []string{"exact", "compilation", "best", "ask"} {
		if tier, err := ParseTier(s); err != nil || string(tier) != s {
			t.Errorf("ParseTier(%q) = %q, %v", s, tier, err)
		}
	}
	if _, err := ParseTier("0.9"); err == nil {
		t.Error("a number is not a tier")
	}
	if Tier("bogus").Accepts(1) {
		t.Error("an unknown tier must apply nothing")
	}
}

func TestYear(t *testing.T) {
	for in, want := range map[string]string{"2014-05-12T07:00:00Z": "2014", "2014-05": "2014", "1999": "1999", "": "", "19": "", "abcd-01": ""} {
		if got := year(in); got != want {
			t.Errorf("year(%q) = %q, want %q", in, got, want)
		}
	}
}
