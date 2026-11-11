package layout

import "testing"

func TestRender(t *testing.T) {
	video := Fields{
		Genre: "AA", Rating: 3, Artist: "Grace and Henry",
		Title: "Autumn Leaves", Ext: ".mp4",
	}
	audio := Fields{
		AlbumArtist: "Acme Records", Album: "Singles", Track: 5,
		Title: "Sunday Brunch", Ext: ".m4a",
	}
	cases := []struct {
		name     string
		template string
		f        Fields
		want     string
	}{
		{"video", "{genre}/{rating}/{artist} - {title}", video,
			"AA/3/Grace and Henry - Autumn Leaves.mp4"},
		{"audio", "{album_artist}/{album}/{track} - {title}", audio,
			"Acme Records/Singles/5 - Sunday Brunch.m4a"},
		{"year from date", "{year}/{title}",
			Fields{Date: "2021-06-18", Title: "X", Ext: ".mp4"}, "2021/X.mp4"},
		{"empty fields -> per-token Unknown labels", "{genre}/{artist}",
			Fields{Ext: ".mp4"}, "Unknown Genre/Unknown Artist.mp4"},
		{"empty album/album_artist/title labels", "{album_artist}/{album}/{title}",
			Fields{Ext: ".m4a"}, "Unknown Artist/Unknown Album/Unknown Title.m4a"},
		{"mixed empty+present tokens in one segment", "{album_artist} - {album}",
			Fields{Album: "Singles", Ext: ".m4a"}, "Unknown Artist - Singles.m4a"},
		{"unrated -> 0", "{rating}/{title}",
			Fields{Rating: -1, Title: "X", Ext: ".mp4"}, "0/X.mp4"},
		{"separators in value become spaces", "{artist}/{title}",
			Fields{Artist: "AC/DC", Title: "Back/Slash", Ext: ".mp3"},
			"AC DC/Back Slash.mp3"},
		{"whitespace collapses", "{title}",
			Fields{Title: "  a   b  ", Ext: ".mp4"}, "a b.mp4"},
		{"accented letters transliterate to ASCII", "{album_artist}/{album}",
			Fields{AlbumArtist: "Motörhead", Album: "Sigur Rós", Ext: ".m4a"},
			"Motorhead/Sigur Ros.m4a"},
		{"multi-char folds", "{title}",
			Fields{Title: "Straße æther", Ext: ".m4a"}, "Strasse aether.m4a"},
		{"symbols become spaces and collapse", "{album_artist}/{title}",
			Fields{AlbumArtist: "Simon & Garfunkel", Title: "Ke$ha", Ext: ".m4a"},
			"Simon Garfunkel/Ke ha.m4a"},
		{"apostrophe stripped", "{album_artist}",
			Fields{AlbumArtist: "Guns N' Roses", Ext: ".m4a"}, "Guns N Roses.m4a"},
		{"kept punctuation: period and parens", "{album}/{title}",
			Fields{Album: "Vol. 2", Title: "Song (Live)", Ext: ".m4a"},
			"Vol. 2/Song (Live).m4a"},
		{"trailing dot trimmed for Windows, internal kept", "{album_artist}",
			Fields{AlbumArtist: "R.E.M.", Ext: ".m4a"}, "R.E.M.m4a"},
		{"non-Latin collapses to fallback", "{album_artist}/{title}",
			Fields{AlbumArtist: "宇多田ヒカル", Title: "First Love", Ext: ".m4a"},
			"Unknown Artist/First Love.m4a"},
		{"reserved Windows name suffixed", "{album}/{title}",
			Fields{Album: "NUL", Title: "con", Ext: ".m4a"}, "NUL_/con_.m4a"},
		{"album_artist falls back to artist when unset", "{album_artist}/{album}/{title}",
			Fields{Artist: "Example Artist", Title: "Quiet Night", Ext: ".m4a"},
			"Example Artist/Unknown Album/Quiet Night.m4a"},
		{"album_artist wins over artist when set", "{album_artist}/{title}",
			Fields{AlbumArtist: "Various Artists", Artist: "Other Artist", Title: "X", Ext: ".m4a"},
			"Various Artists/X.m4a"},
		{"both artists unset -> Unknown Artist", "{album_artist}/{title}",
			Fields{Title: "X", Ext: ".m4a"}, "Unknown Artist/X.m4a"},
		{"no extension", "{genre}/{title}",
			Fields{Genre: "AA", Title: "X"}, "AA/X"},
		{"leading/trailing slashes trimmed", "/{genre}/",
			Fields{Genre: "AA", Ext: ".mp4"}, "AA.mp4"},
		{"conditional suffix renders when track set", `{album}/{track" - "}{title}`,
			Fields{Album: "Singles", Track: 5, Title: "Sunday Brunch", Ext: ".m4a"},
			"Singles/5 - Sunday Brunch.m4a"},
		{"conditional suffix collapses when track unset", `{album}/{track" - "}{title}`,
			Fields{Album: "Singles", Title: "Sunday Brunch", Ext: ".m4a"},
			"Singles/Sunday Brunch.m4a"},
		{"audio default: untracked drops number and separator",
			`{album_artist}/{album}/{track" - "}{title}`,
			Fields{Artist: "Example Artist", Title: "Never Waiting", Ext: ".m4a"},
			"Example Artist/Unknown Album/Never Waiting.m4a"},
		{"conditional prefix renders when year present", `{title}{" ("year")"}`,
			Fields{Title: "Hello", Date: "2015-10-23", Ext: ".m4a"}, "Hello (2015).m4a"},
		{"conditional prefix collapses when year absent", `{title}{" ("year")"}`,
			Fields{Title: "Hello", Ext: ".m4a"}, "Hello.m4a"},
		{"conditional rating collapses when unrated", `{title}{" ["rating"]"}`,
			Fields{Title: "Hello", Rating: -1, Ext: ".m4a"}, "Hello.m4a"},
		{"photo date-tree keeps the original filename", `{year}/{month"/"}{filename}`,
			Fields{Date: "2025-07-14 10:02:11", Base: "IMG_6925", Ext: ".JPG"},
			"2025/07/IMG_6925.JPG"},
		{"month level truncates when the date has no month", `{year}/{month"/"}{filename}`,
			Fields{Date: "2025", Base: "IMG_6925", Ext: ".JPG"}, "2025/IMG_6925.JPG"},
		{"undated file gets Unknown Year, keeps its name", `{year}/{month"/"}{filename}`,
			Fields{Base: "screenshot", Ext: ".png"}, "Unknown Year/screenshot.png"},
		{"raw EXIF colon date yields a month", "{year}/{month}",
			Fields{Date: "2025:07:14 10:02:11", Ext: ".JPG"}, "2025/07.JPG"},
		{"out-of-range month is treated as absent", `{year}/{month"/"}{filename}`,
			Fields{Date: "2025-13-01", Base: "a", Ext: ".JPG"}, "2025/a.JPG"},
		{"plain month with no date falls back to a label", "{year}/{month}",
			Fields{Ext: ".JPG"}, "Unknown Year/Unknown Month.JPG"},
	}
	for _, c := range cases {
		got, err := Render(c.template, c.f)
		if err != nil {
			t.Errorf("%s: unexpected error: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: Render = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestRenderTraversalSafe(t *testing.T) {
	// A malicious value cannot escape the library root or inject dirs.
	got, err := Render("{artist}/{title}", Fields{
		Artist: "../../etc", Title: "..", Ext: ".mp4",
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	// "../../etc" -> slashes become spaces, leading/trailing dots trimmed
	// -> "etc"; ".." title -> trimmed empty -> Unknown.
	if got != "etc/Unknown.mp4" {
		t.Fatalf("traversal not neutralized: %q", got)
	}
}

func TestValidate(t *testing.T) {
	if err := Validate("{genre}/{artist} - {title}"); err != nil {
		t.Errorf("valid template rejected: %v", err)
	}
	// Conditional affixes are valid format codes.
	for _, ok := range []string{
		`{album}/{track" - "}{title}`,
		`{title}{" ("year")"}`,
		`{"["rating"]"}`,
	} {
		if err := Validate(ok); err != nil {
			t.Errorf("valid template %q rejected: %v", ok, err)
		}
	}
	if err := Validate(""); err == nil {
		t.Error("empty template should be rejected")
	}
	if err := Validate("{genre}/{bogus}"); err == nil {
		t.Error("unknown token should be rejected")
	}
	// Malformed format codes are rejected.
	for _, bad := range []string{
		`{"x}`,        // unterminated quote / no token
		`{bad token}`, // space in code
		`{}`,          // no token
	} {
		if err := Validate(bad); err == nil {
			t.Errorf("malformed template %q should be rejected", bad)
		}
	}
	// Render surfaces the same validation error.
	if _, err := Render("{nope}", Fields{}); err == nil {
		t.Error("Render should reject unknown token")
	}
}

// TestMissing covers the four templates config.DefaultStructure hands out
// (spelled literally here, since config imports layout and not the other
// way round). What matters is which tokens divert a file to the inbox and,
// just as much, which ones deliberately do not.
func TestMissing(t *testing.T) {
	const (
		photo = `{year}/{month"/"}{filename}`
		video = `{genre}/{rating}/{artist} - {title}`
		audio = `{album_artist}/{album}/{track" - "}{title}`
	)
	cases := []struct {
		name     string
		template string
		f        Fields
		want     []string
	}{
		{
			"photo fully dated", photo,
			Fields{Date: "2026-08-14", Base: "IMG_4312", Ext: ".heic"}, nil,
		},
		{
			// The month level truncates by design, so a year-only file is
			// placed at 2026/IMG_4312.heic, not diverted.
			"photo year only", photo,
			Fields{Date: "2026", Base: "IMG_4312", Ext: ".heic"}, []string{},
		},
		{
			"photo undated", photo,
			Fields{Base: "Screenshot", Ext: ".png"}, []string{"year"},
		},
		{
			// rating is 0 when unset and renders "0", so it never diverts.
			"video untagged but rated zero", video,
			Fields{Genre: "Docs", Artist: "A", Title: "B"}, nil,
		},
		{
			"video no genre or title", video,
			Fields{Artist: "A"}, []string{"genre", "title"},
		},
		{
			// album_artist falls back to artist before it counts as missing.
			"audio album_artist falls back to artist", audio,
			Fields{Artist: "A", Album: "B", Title: "C"}, nil,
		},
		{
			"audio bare file", audio,
			Fields{}, []string{"album_artist", "album", "title"},
		},
		{
			// A value with no ASCII fold scrubs to nothing, which is exactly
			// when Render substitutes a label — so it must count as missing.
			"title with no latin fold", audio,
			Fields{Artist: "A", Album: "B", Title: "日本語"}, []string{"title"},
		},
		{
			// Repeated tokens are reported once.
			"deduplicated", "{title}/{title}", Fields{}, []string{"title"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Missing(c.template, c.f)
			if len(got) != len(c.want) {
				t.Fatalf("Missing(%q) = %v, want %v", c.template, got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("Missing(%q) = %v, want %v", c.template, got, c.want)
				}
			}
		})
	}
}

// TestMissingAgreesWithRender is the property that makes Missing safe to
// branch on: it is empty exactly when Render places a file without falling
// back to an "Unknown" label.
func TestMissingAgreesWithRender(t *testing.T) {
	const photo = `{year}/{month"/"}{filename}`
	for _, c := range []struct {
		f       Fields
		unknown bool
	}{
		{Fields{Date: "2026-08-14", Base: "a", Ext: ".jpg"}, false},
		{Fields{Date: "2026", Base: "a", Ext: ".jpg"}, false},
		{Fields{Base: "a", Ext: ".jpg"}, true},
	} {
		got, err := Render(photo, c.f)
		if err != nil {
			t.Fatalf("Render: %v", err)
		}
		hasUnknown := len(Missing(photo, c.f)) > 0
		if hasUnknown != c.unknown {
			t.Errorf("Missing said %v for %q", hasUnknown, got)
		}
	}
}
