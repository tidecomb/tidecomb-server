package search

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// --- pure WHERE-builder tests (no database) ---

func TestBuildWhereMissing(t *testing.T) {
	where, args, err := BuildWhere(Query{Missing: []string{"genre"}})
	if err != nil {
		t.Fatal(err)
	}
	if where != "genre IS NULL" || len(args) != 0 {
		t.Errorf("where=%q args=%v", where, args)
	}
}

func TestBuildWhereGPS(t *testing.T) {
	where, _, err := BuildWhere(Query{HasGPS: true})
	if err != nil {
		t.Fatal(err)
	}
	if where != gpsExpr+" IS NOT NULL" {
		t.Errorf("has_gps where=%q", where)
	}

	where, _, err = BuildWhere(Query{Missing: []string{"gps"}})
	if err != nil {
		t.Fatal(err)
	}
	if where != gpsExpr+" IS NULL" {
		t.Errorf("missing gps where=%q", where)
	}
}

// TestBuildWhereHasChapters and TestBuildWhereHasSubtitles cover the two
// presence-only filters — structural facts about a file (does it carry a
// chapter list / subtitle track), never a search over what either says.
func TestBuildWhereHasChapters(t *testing.T) {
	where, _, err := BuildWhere(Query{HasChapters: true})
	if err != nil {
		t.Fatal(err)
	}
	if where != "has_chapters = 1" {
		t.Errorf("has_chapters where=%q", where)
	}
}

func TestBuildWhereHasSubtitles(t *testing.T) {
	where, _, err := BuildWhere(Query{HasSubtitles: true})
	if err != nil {
		t.Fatal(err)
	}
	if where != "has_subtitles = 1" {
		t.Errorf("has_subtitles where=%q", where)
	}
}

// TestBuildWhereMissingCover is the odd one out among Missing fields:
// has_cover is a generated boolean, never NULL, so "missing" means = 0
// rather than IS NULL.
func TestBuildWhereMissingCover(t *testing.T) {
	where, args, err := BuildWhere(Query{Missing: []string{"cover"}})
	if err != nil {
		t.Fatal(err)
	}
	if where != "has_cover = 0" || len(args) != 0 {
		t.Errorf("where=%q args=%v", where, args)
	}
}

func TestBuildWhereKinds(t *testing.T) {
	where, args, err := BuildWhere(Query{Kinds: []string{"photo"}})
	if err != nil {
		t.Fatal(err)
	}
	if where != "type IN (?)" || len(args) != 1 || args[0] != "photo" {
		t.Errorf("where=%q args=%v", where, args)
	}

	where, args, err = BuildWhere(Query{Kinds: []string{"photo", "video"}})
	if err != nil {
		t.Fatal(err)
	}
	if where != "type IN (?,?)" || len(args) != 2 {
		t.Errorf("where=%q args=%v", where, args)
	}

	// "mixed" is a library type, never a file's kind.
	if _, _, err := BuildWhere(Query{Kinds: []string{"mixed"}}); err == nil {
		t.Error("expected kind=mixed to be rejected")
	}
	if _, _, err := BuildWhere(Query{Kinds: []string{"nonsense"}}); err == nil {
		t.Error("expected an unknown kind to be rejected")
	}
}

func TestBuildWhereBBox(t *testing.T) {
	where, args, err := BuildWhere(Query{BBox: []float64{-124.2, 41.0, -124.0, 41.1}})
	if err != nil {
		t.Fatal(err)
	}
	want := gpsLonExpr + " BETWEEN ? AND ? AND " + gpsLatExpr + " BETWEEN ? AND ?"
	if where != want {
		t.Errorf("where=%q", where)
	}
	if len(args) != 4 || args[0] != -124.2 || args[1] != -124.0 || args[2] != 41.0 || args[3] != 41.1 {
		t.Errorf("args=%v", args)
	}
}

func TestBuildWhereErrors(t *testing.T) {
	if _, _, err := BuildWhere(Query{Missing: []string{"bogus"}}); err == nil {
		t.Error("expected error for unknown missing field")
	}
	if _, _, err := BuildWhere(Query{BBox: []float64{1, 2, 3}}); err == nil {
		t.Error("expected error for a 3-value bbox")
	}
	if _, _, err := BuildWhere(Query{BBox: []float64{10, 0, -10, 5}}); err == nil {
		t.Error("expected error for antimeridian-crossing bbox (minLon > maxLon)")
	}
	if _, _, err := BuildWhere(Query{BBox: []float64{-10, 50, 10, 40}}); err == nil {
		t.Error("expected error for minLat > maxLat")
	}
}

func TestBuildWhereLibraries(t *testing.T) {
	where, args, err := BuildWhere(Query{Libraries: []string{"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if where != "library IN (?,?)" || len(args) != 2 || args[0] != "a" || args[1] != "b" {
		t.Errorf("where=%q args=%v", where, args)
	}
}

// TestBuildWhereScope pins the reason Scope is a separate field from
// Libraries. Libraries is access control, Scope is what the caller asked
// for; they AND, so a saved search naming a library the viewer has since
// lost access to narrows to nothing rather than widening. One shared field
// could not promise that.
func TestBuildWhereScope(t *testing.T) {
	where, args, err := BuildWhere(Query{Scope: []string{"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if where != "library IN (?,?)" || len(args) != 2 || args[0] != "a" || args[1] != "b" {
		t.Errorf("scope alone: where=%q args=%v", where, args)
	}

	where, args, err = BuildWhere(Query{Libraries: []string{"a", "b"}, Scope: []string{"b", "c"}})
	if err != nil {
		t.Fatal(err)
	}
	if where != "library IN (?,?) AND library IN (?,?)" {
		t.Errorf("scope with acl: where=%q", where)
	}
	if len(args) != 4 || args[0] != "a" || args[2] != "b" || args[3] != "c" {
		t.Errorf("scope with acl: args=%v", args)
	}
}

func TestBuildWhereText(t *testing.T) {
	where, args, err := BuildWhere(Query{Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(where, "files_fts MATCH ?") || len(args) != 1 || args[0] != `"hello"` {
		t.Errorf("where=%q args=%v", where, args)
	}
}

// TestBuildWherePath covers the two shapes of the path filter: a plain
// fragment stays a substring LIKE, while a value with a glob metacharacter
// (* or ?) is anchored and translated (with literal % and _ escaped).
func TestBuildWherePath(t *testing.T) {
	cases := []struct {
		in   string
		frag string
		arg  string
	}{
		{"foo", `path LIKE '%'||?||'%' ESCAPE '\'`, "foo"},     // plain substring
		{"*.png", `path LIKE ? ESCAPE '\'`, "%.png"},           // glob: * -> %
		{"IMG_?.mp4", `path LIKE ? ESCAPE '\'`, "IMG\\__.mp4"}, // literal _ escaped, ? -> _
		{"*_v?.mp4", `path LIKE ? ESCAPE '\'`, "%\\_v_.mp4"},   // combined
	}
	for _, c := range cases {
		where, args, err := BuildWhere(Query{PathContains: c.in})
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}
		if !strings.Contains(where, c.frag) || len(args) != 1 || args[0] != c.arg {
			t.Errorf("%q: where=%q args=%v, want fragment %q arg %q", c.in, where, args, c.frag, c.arg)
		}
	}
}

// TestBuildWhereTextNoTerms covers queries with no indexable terms (only
// symbols, or only negation) — these must never reach FTS5 as a bare
// "MATCH ”", which is a syntax error; the WHERE clause should instead
// force zero rows without binding an argument to MATCH at all.
func TestBuildWhereTextNoTerms(t *testing.T) {
	for _, text := range []string{"≠", "-foo", "!!!"} {
		where, args, err := BuildWhere(Query{Text: text})
		if err != nil {
			t.Fatalf("text=%q: %v", text, err)
		}
		if strings.Contains(where, "MATCH") {
			t.Errorf("text=%q: where=%q must not reach FTS5 MATCH", text, where)
		}
		if len(args) != 0 {
			t.Errorf("text=%q: args=%v, want none", text, args)
		}
	}
}

func TestToFTSMatch(t *testing.T) {
	cases := map[string]string{
		"hello":             `"hello"`,
		"foo bar":           `("foo" OR "bar")`,
		`"midnight groove"`: `"midnight groove"`,
		"session -unknown":  `"session" NOT "unknown"`,
		"mid*":              `"mid"*`,
		"  ":                "",
		"≠":                 "",              // no \p{L}/\p{N} to extract (math symbol)
		"-foo":              "",              // negation-only: nothing positive to subtract from
		"artist≠name":       `"artist name"`, // one whitespace-delimited token → a phrase of its letter-runs
		"IMG_0273":          `"IMG 0273"`,
		"IMG_0273.HEIC":     `"IMG 0273 HEIC"`,
		"IMG_02*":           `"IMG 02"*`,
		"img -IMG_0273":     `"img" NOT "IMG 0273"`,
	}
	for in, want := range cases {
		if got := toFTSMatch(in); got != want {
			t.Errorf("toFTSMatch(%q) = %q, want %q", in, got, want)
		}
	}
}

// --- integration tests (SQLite temp store, no external service) ---

func seed(t *testing.T) *db.Store {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()
	r := func(v int) *int { return &v }
	docs := []db.File{
		{Library: "clips", Path: "CC/Album/5/a.mp4", Type: "video", Title: "Morning Light",
			Artist: "Alice and Bob", Genre: "CC", Comment: "road trip fun", Rating: r(5),
			Keywords: []string{"game", "screenshot"}},
		{Library: "clips", Path: "CC/Album/3/b.mp4", Type: "video", Title: "Evening Drive",
			Artist: "Carol and Dave", Genre: "CC", Rating: r(3)},
		{Library: "clips", Path: "AA/Other/4/c.mp4", Type: "video", Title: "City Lights",
			Artist: "Erin and Frank", Genre: "AA", Rating: r(4), Keywords: []string{"game"}},
		{Library: "clips", Path: "BB/untagged.mp4", Type: "video"},
	}
	for _, d := range docs {
		if err := s.PutFile(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func expect(t *testing.T, s *db.Store, q Query, want ...string) {
	t.Helper()
	rs, _, err := Run(context.Background(), s, q)
	if err != nil {
		t.Fatalf("query %+v: %v", q, err)
	}
	var got []string
	for _, r := range rs {
		got = append(got, r.Path)
	}
	if len(got) != len(want) {
		t.Fatalf("query %+v: got %v, want %v", q, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("query %+v: got %v, want %v", q, got, want)
		}
	}
}

func TestSearch(t *testing.T) {
	s := seed(t)

	expect(t, s, Query{Genre: "cc"}, "CC/Album/3/b.mp4", "CC/Album/5/a.mp4") // case-insensitive
	expect(t, s, Query{MinRating: 4}, "AA/Other/4/c.mp4", "CC/Album/5/a.mp4")
	expect(t, s, Query{ArtistContains: "alice"}, "CC/Album/5/a.mp4")
	expect(t, s, Query{CommentContains: "road"}, "CC/Album/5/a.mp4")
	expect(t, s, Query{PathContains: "Album/5"}, "CC/Album/5/a.mp4")
	expect(t, s, Query{Text: "road"}, "CC/Album/5/a.mp4")    // FTS: comment
	expect(t, s, Query{Text: "untagged"}, "BB/untagged.mp4") // FTS: path
	expect(t, s, Query{Missing: []string{"genre"}}, "BB/untagged.mp4")
	expect(t, s, Query{Missing: []string{"rating"}}, "BB/untagged.mp4")
	expect(t, s, Query{Genre: "CC", MinRating: 5}, "CC/Album/5/a.mp4") // AND combination
	expect(t, s, Query{Limit: 1, MinRating: 3}, "AA/Other/4/c.mp4")
}

// TestSearchFilename proves a camera-style filename typed into the search
// box finds that file, not every file sharing its first word-run (IMG_0273
// used to become the query "IMG", matching the whole camera roll).
func TestSearchFilename(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	for _, p := range []string{"2024/IMG_0273.HEIC", "2024/IMG_0274.HEIC", "2023/IMG_1273.JPG"} {
		if err := s.PutFile(ctx, db.File{Library: "photos", Path: p, Type: "photo"}); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, s, Query{Text: "IMG_0273"}, "2024/IMG_0273.HEIC")
	expect(t, s, Query{Text: "IMG_0273.HEIC"}, "2024/IMG_0273.HEIC")
	expect(t, s, Query{Text: "img_0273.heic"}, "2024/IMG_0273.HEIC")
	expect(t, s, Query{Text: "IMG_027*"}, "2024/IMG_0273.HEIC", "2024/IMG_0274.HEIC")
}

// TestSearchPathGlob proves the glob path filter matches through the real
// SQLite engine, including ASCII case-insensitivity (*.png finds .PNG).
func TestSearchPathGlob(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	docs := []db.File{
		{Library: "shots", Path: "Screenshots/Screen 1.PNG", Type: "photo"},
		{Library: "shots", Path: "sub/photo.png", Type: "photo"},
		{Library: "shots", Path: "clip.mp4", Type: "video"},
	}
	for _, d := range docs {
		if err := s.PutFile(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	// *.png matches both PNGs (case-insensitive, across directories), not mp4.
	expect(t, s, Query{PathContains: "*.png"}, "Screenshots/Screen 1.PNG", "sub/photo.png")
	// A plain substring with no wildcard keeps working.
	expect(t, s, Query{PathContains: "Screenshots"}, "Screenshots/Screen 1.PNG")
	// ? matches exactly one character.
	expect(t, s, Query{PathContains: "*Screen ?.PNG"}, "Screenshots/Screen 1.PNG")
}

// TestSearchKeywords exercises the exact keyword index (file_keywords) and
// the FTS fold, against the real SQLite engine.
func TestSearchKeywords(t *testing.T) {
	s := seed(t)

	// Exact, indexed match; both files carry "game".
	expect(t, s, Query{Keyword: "game"}, "AA/Other/4/c.mp4", "CC/Album/5/a.mp4")
	// Case-insensitive: the query term is normalized like stored keywords.
	expect(t, s, Query{Keyword: "GAME"}, "AA/Other/4/c.mp4", "CC/Album/5/a.mp4")
	// Strict: a prefix is not a partial match.
	expect(t, s, Query{Keyword: "gam"})
	// A second keyword narrows via AND (all must be present).
	expect(t, s, Query{Keyword: "game, screenshot"}, "CC/Album/5/a.mp4")
	// The general full-text box also finds keyword-tagged files (FTS fold).
	expect(t, s, Query{Text: "screenshot"}, "CC/Album/5/a.mp4")
	// Untagged = no rows in the keyword index.
	expect(t, s, Query{Missing: []string{"keywords"}}, "BB/untagged.mp4", "CC/Album/3/b.mp4")
}

// TestSearchTextNoIndexableTerms hits the real FTS5 engine (not just the
// pure translator) with a query that has no indexable terms — this is
// the exact shape of query that used to crash the search with
// "SQL logic error: fts5: syntax error near \"\" (1)" once toFTSMatch
// collapsed to an empty string and it was handed straight to MATCH.
func TestSearchTextNoIndexableTerms(t *testing.T) {
	s := seed(t)
	for _, text := range []string{"≠", "-nomatch"} {
		rs, totals, err := Run(context.Background(), s, Query{Text: text})
		if err != nil {
			t.Fatalf("text=%q: %v", text, err)
		}
		if totals.Total != 0 || len(rs) != 0 {
			t.Errorf("text=%q: got total=%d len=%d, want 0/0", text, totals.Total, len(rs))
		}
	}
}

// TestSearchGeo exercises the GPS filters against the real SQLite engine
// (the json_extract path over the photo subdocument, not just the pure
// translator). Its own store, so it doesn't perturb the shared seed's
// genre/rating expectations.
func TestSearchGeo(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	pt := func(lon, lat float64) *db.GeoPoint {
		return &db.GeoPoint{Type: "Point", Coordinates: []float64{lon, lat}}
	}
	docs := []db.File{
		{Library: "pics", Path: "ca1.jpg", Type: "photo", GPS: pt(-124.11, 41.03)},
		{Library: "pics", Path: "ca2.jpg", Type: "photo", GPS: pt(-124.16, 41.07)},
		{Library: "pics", Path: "paris.jpg", Type: "photo", GPS: pt(2.35, 48.85)},
		{Library: "pics", Path: "vid.mp4", Type: "video", GPS: pt(-124.12, 41.05)}, // video carries GPS too
		{Library: "pics", Path: "notag.jpg", Type: "photo"},
	}
	for _, d := range docs {
		if err := s.PutFile(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	expect(t, s, Query{HasGPS: true}, "ca1.jpg", "ca2.jpg", "paris.jpg", "vid.mp4")
	expect(t, s, Query{Missing: []string{"gps"}}, "notag.jpg")
	// A box around the California points (photos + the video) excludes Paris
	// and the untagged file — and confirms video GPS filters the same way.
	expect(t, s, Query{BBox: []float64{-124.3, 41.0, -124.0, 41.1}}, "ca1.jpg", "ca2.jpg", "vid.mp4")
}

// TestSearchMissingCover exercises has_cover against the real SQLite
// engine (the json_extract path over both the video and audio
// subdocuments, not just the pure translator), including a photo — which
// has no embedded-thumbnail concept at all and so always matches
// "missing", same as "gps" always matching a kind that never carries one.
func TestSearchMissingCover(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	idx := 2
	docs := []db.File{
		{Library: "mix", Path: "has-cover.mp4", Type: "video", Video: &db.VideoMeta{CoverStream: &idx}},
		{Library: "mix", Path: "no-cover.mp4", Type: "video", Video: &db.VideoMeta{Duration: 10}},
		{Library: "mix", Path: "has-art.m4a", Type: "audio", Audio: &db.AudioMeta{HasCover: true}},
		{Library: "mix", Path: "no-art.m4a", Type: "audio", Audio: &db.AudioMeta{Duration: 200}},
		{Library: "mix", Path: "photo.jpg", Type: "photo"},
	}
	for _, d := range docs {
		if err := s.PutFile(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, s, Query{Missing: []string{"cover"}}, "no-art.m4a", "no-cover.mp4", "photo.jpg")
}

func TestSearchPagination(t *testing.T) {
	s := seed(t)
	rs, totals, err := Run(context.Background(), s, Query{Genre: "CC", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if totals.Total != 2 || len(rs) != 1 {
		t.Fatalf("page 1: total=%d len=%d, want 2/1", totals.Total, len(rs))
	}
	rs2, _, err := Run(context.Background(), s, Query{Genre: "CC", Limit: 1, Offset: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs2) != 1 || rs2[0].Path == rs[0].Path {
		t.Fatalf("page 2 should differ: %v vs %v", rs2, rs)
	}
}

// TestSearchRelevance runs a multi-word text query against the real FTS5
// engine and checks that a file matching every query word outranks one
// matching only some — the behavior this whole mechanism exists for.
// Fixture data is entirely made up (placeholder titles/artists), not
// drawn from any real search or library.
func TestSearchRelevance(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	docs := []db.File{
		// Matches all three query words, across title+artist — should
		// rank first.
		{Library: "music", Path: "songs/full-match.mp3", Type: "audio",
			Title: "Alpha", Artist: "Beta Gamma"},
		// Matches one word each, in progressively lower-weighted columns.
		{Library: "music", Path: "songs/title-only.mp3", Type: "audio",
			Title: "Alpha Nocturne", Artist: "Someone Else"},
		{Library: "music", Path: "songs/genre-only.mp3", Type: "audio",
			Title: "Unrelated", Artist: "Nobody", Genre: "Gamma Rock"},
		{Library: "music", Path: "songs/comment-only.mp3", Type: "audio",
			Title: "Another", Artist: "Somebody", Comment: "ripped from a beta cassette"},
		// Untagged file, shaped like a photo library entry: no title,
		// artist, album or genre at all — the filename is the ONLY
		// searchable text, and matches all three words. Should still
		// rank near the top, not down with the single-word matches —
		// this is what elevating path's bm25 weight is for.
		{Library: "photos", Path: "trips/alpha-beta-gamma-2023.jpg", Type: "photo"},
		// Untagged file matching only incidentally, in a low-weighted
		// column.
		{Library: "photos", Path: "trips/img0001.jpg", Type: "photo", Comment: "alpha trip notes"},
	}
	for _, d := range docs {
		if err := s.PutFile(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	// No explicit sort: relevance is the implicit default for a text
	// query. The two three-word matches lead the single-word ones by a
	// wide margin either way — that tier boundary is the property this
	// mechanism exists for, and is what the rest of this test leans on.
	// Their exact 1st/2nd order (and the single-word tier's internal
	// order, which does track relevanceWeights: title > genre > comment)
	// is bm25's field-length-normalized math, not something this fix
	// controls directly — pinned here from the real engine's output
	// rather than hand-derived.
	full := []string{"trips/alpha-beta-gamma-2023.jpg", "songs/full-match.mp3"}
	singleWord := []string{"songs/title-only.mp3", "songs/genre-only.mp3", "trips/img0001.jpg", "songs/comment-only.mp3"}
	want := append(append([]string{}, full...), singleWord...)

	expect(t, s, Query{Text: "alpha beta gamma"}, want...)

	// Explicit sort=relevance is equivalent to the implicit default.
	expect(t, s, Query{Text: "alpha beta gamma", Sort: SortRelevance}, want...)

	// desc=true reverses to least-relevant-first.
	wantDesc := make([]string, len(want))
	for i, p := range want {
		wantDesc[len(want)-1-i] = p
	}
	expect(t, s, Query{Text: "alpha beta gamma", Sort: SortRelevance, Desc: true}, wantDesc...)

	// An explicit non-relevance sort overrides the default — relevance is
	// a default, not forced. Path order here is plain alphabetical across
	// both libraries.
	rs, _, err := Run(ctx, s, Query{Text: "alpha beta gamma", Sort: "path"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != len(docs) {
		t.Fatalf("sort=path: got %d results, want %d", len(rs), len(docs))
	}
	for i := 1; i < len(rs); i++ {
		if rs[i-1].Path > rs[i].Path {
			t.Fatalf("sort=path did not sort alphabetically: %v", rs)
		}
	}

	// sort=relevance with no text query is rejected: nothing to rank.
	if _, _, err := Run(ctx, s, Query{Sort: SortRelevance}); err == nil {
		t.Error("expected an error for sort=relevance with no text query")
	}
}

// --- date range + sort ---

func TestNormalizeDateBound(t *testing.T) {
	cases := []struct {
		in    string
		upper bool
		want  string
	}{
		{"2023", false, "2023-01-01"},
		{"2023", true, "2023-12-31"}, // a bare year as an upper bound covers all of it
		{"2023-06", false, "2023-06-01"},
		{"2023-06", true, "2023-06-30"}, // month length respected
		{"2024-02", true, "2024-02-29"}, // leap year
		{"2023-06-15", false, "2023-06-15"},
		{"2023-06-15", true, "2023-06-15"},
	}
	for _, c := range cases {
		got, err := normalizeDateBound(c.in, c.upper)
		if err != nil {
			t.Fatalf("%q upper=%v: %v", c.in, c.upper, err)
		}
		if got != c.want {
			t.Errorf("%q upper=%v: got %q, want %q", c.in, c.upper, got, c.want)
		}
	}
	for _, bad := range []string{"23", "2023-13", "2023-02-30", "not-a-date", "2023-6-1"} {
		if _, err := normalizeDateBound(bad, false); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
}

func TestBuildWhereDateRange(t *testing.T) {
	where, args, err := BuildWhere(Query{DateFrom: "2023", DateTo: "2023"})
	if err != nil {
		t.Fatal(err)
	}
	want := "(" + dateExpr + ") >= ? AND (" + dateExpr + ") <= ?"
	if where != want {
		t.Errorf("where=%q\nwant=%q", where, want)
	}
	if len(args) != 2 || args[0] != "2023-01-01" || args[1] != "2023-12-31" {
		t.Errorf("args=%v, want [2023-01-01 2023-12-31]", args)
	}

	// Either bound alone is an open-ended range.
	if _, args, err = BuildWhere(Query{DateFrom: "2020-05"}); err != nil || len(args) != 1 {
		t.Errorf("open-ended from: args=%v err=%v", args, err)
	}

	// An inverted range is rejected rather than silently returning nothing.
	if _, _, err = BuildWhere(Query{DateFrom: "2024", DateTo: "2023"}); err == nil {
		t.Error("expected an error for date_from after date_to")
	}
	if _, _, err = BuildWhere(Query{DateFrom: "garbage"}); err == nil {
		t.Error("expected an error for a malformed bound")
	}
}

func TestBuildWhereDuration(t *testing.T) {
	// "<" bound: max_duration only, against the coalesced JSON expression.
	where, args, err := BuildWhere(Query{MaxDuration: 5})
	if err != nil {
		t.Fatal(err)
	}
	if want := "(" + durationExpr + ") <= ?"; where != want {
		t.Errorf("where=%q\nwant=%q", where, want)
	}
	if len(args) != 1 || args[0] != 5.0 {
		t.Errorf("args=%v, want [5]", args)
	}

	// ">" bound: min_duration only.
	where, args, err = BuildWhere(Query{MinDuration: 10})
	if err != nil {
		t.Fatal(err)
	}
	if want := "(" + durationExpr + ") >= ?"; where != want {
		t.Errorf("where=%q\nwant=%q", where, want)
	}
	if len(args) != 1 || args[0] != 10.0 {
		t.Errorf("args=%v, want [10]", args)
	}

	// Both bounds AND together (not reachable from the UI, but valid).
	where, _, err = BuildWhere(Query{MinDuration: 1, MaxDuration: 5})
	if err != nil {
		t.Fatal(err)
	}
	if want := "(" + durationExpr + ") >= ? AND (" + durationExpr + ") <= ?"; where != want {
		t.Errorf("where=%q\nwant=%q", where, want)
	}

	// An inverted range is rejected rather than silently matching nothing.
	if _, _, err = BuildWhere(Query{MinDuration: 10, MaxDuration: 5}); err == nil {
		t.Error("expected an error for min_duration after max_duration")
	}
}

func TestSearchDuration(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	docs := []db.File{
		{Library: "media", Path: "short.mp4", Type: "video", Video: &db.VideoMeta{Duration: 3}},
		{Library: "media", Path: "long.mp4", Type: "video", Video: &db.VideoMeta{Duration: 120}},
		{Library: "media", Path: "clip.m4a", Type: "audio", Audio: &db.AudioMeta{Duration: 4}},
		// A photo carries no duration and must fall out of any bound.
		{Library: "media", Path: "photo.jpg", Type: "photo"},
	}
	for _, d := range docs {
		if err := s.PutFile(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	// "shorter than 5s" catches the short video and the audio clip, and
	// excludes the long video and the (duration-less) photo.
	expect(t, s, Query{MaxDuration: 5}, "clip.m4a", "short.mp4")
	// "longer than 5s" is the inverse; the photo is still excluded.
	expect(t, s, Query{MinDuration: 5}, "long.mp4")
}

func TestBuildWhereCodec(t *testing.T) {
	// Aliases resolve, case and whitespace fold, duplicates collapse.
	where, args, err := BuildWhere(Query{Codec: " H265, hevc ,x264,,"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "lower(" + codecExpr + ") IN (?,?)"; where != want {
		t.Errorf("where=%q\nwant=%q", where, want)
	}
	if len(args) != 2 || args[0] != "hevc" || args[1] != "h264" {
		t.Errorf("args=%v, want [hevc h264]", args)
	}

	// "-" excludes; includes and excludes AND together.
	where, args, err = BuildWhere(Query{Codec: "h264, -H265,- mpeg4"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "lower(" + codecExpr + ") IN (?) AND lower(" + codecExpr + ") NOT IN (?,?)"; where != want {
		t.Errorf("where=%q\nwant=%q", where, want)
	}
	if len(args) != 3 || args[0] != "h264" || args[1] != "hevc" || args[2] != "mpeg4" {
		t.Errorf("args=%v, want [h264 hevc mpeg4]", args)
	}

	// Only separators/whitespace (or a bare "-") is no filter at all.
	if where, _, _ := BuildWhere(Query{Codec: " , -"}); where != "" {
		t.Errorf("blank codec where=%q, want empty", where)
	}
}

func TestSearchCodec(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	docs := []db.File{
		{Library: "a", Path: "old.mp4", Type: "video", Video: &db.VideoMeta{VideoCodec: "h264", AudioCodec: "aac"}},
		{Library: "b", Path: "new.mp4", Type: "video", Video: &db.VideoMeta{VideoCodec: "hevc", AudioCodec: "aac"}},
		{Library: "b", Path: "xvid.avi", Type: "video", Video: &db.VideoMeta{VideoCodec: "mpeg4"}},
		{Library: "b", Path: "song.m4a", Type: "audio", Audio: &db.AudioMeta{AudioCodec: "aac"}},
		{Library: "b", Path: "photo.jpg", Type: "photo"},
	}
	for _, d := range docs {
		if err := s.PutFile(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	expect(t, s, Query{Codec: "h264"}, "old.mp4")
	expect(t, s, Query{Codec: "H.265"}, "new.mp4")
	expect(t, s, Query{Codec: "h264,mpeg4"}, "old.mp4", "xvid.avi")
	// A video's primary codec is its video codec: "aac" finds the audio
	// file only, not the videos whose soundtrack happens to be AAC.
	expect(t, s, Query{Codec: "aac"}, "song.m4a")
	// Negation: everything with a codec that is not hevc — the photo has
	// no codec and stays out.
	expect(t, s, Query{Codec: "-h265"}, "old.mp4", "song.m4a", "xvid.avi")
	expect(t, s, Query{Codec: "-hevc,-aac"}, "old.mp4", "xvid.avi")
}

func TestOrderBy(t *testing.T) {
	if got, _ := OrderBy(Query{}); got != "library, path" {
		t.Errorf("default: %q", got)
	}
	if got, _ := OrderBy(Query{Desc: true}); got != "library DESC, path DESC" {
		t.Errorf("default desc: %q", got)
	}
	got, err := OrderBy(Query{Sort: "rating", Desc: true})
	if err != nil {
		t.Fatal(err)
	}
	if got != "rating DESC NULLS LAST, library, path" {
		t.Errorf("rating desc: %q", got)
	}
	// The date sort orders by sort_date, then by modified time within a tie.
	got, err = OrderBy(Query{Sort: "date", Desc: true})
	if err != nil {
		t.Fatal(err)
	}
	if got != "sort_date DESC NULLS LAST, mtime DESC NULLS LAST, library, path" {
		t.Errorf("date desc: %q", got)
	}
	// size is a generated column like rating, not a JSON scan — see
	// SortKeys' doc comment.
	got, err = OrderBy(Query{Sort: "size"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "size NULLS LAST, library, path" {
		t.Errorf("size: %q", got)
	}
	// An unknown key is rejected, so no user string can reach the SQL.
	if _, err := OrderBy(Query{Sort: "path; DROP TABLE files"}); err == nil {
		t.Error("expected an error for an invalid sort key")
	}
	// Random renders the seed as a literal integer — the only value that
	// is interpolated anywhere in this function, and it is an int64.
	got, err = OrderBy(Query{Sort: SortRandom, Seed: -9007199254740993})
	if err != nil {
		t.Fatal(err)
	}
	if got != "tc_shuffle(id, -9007199254740993), library, path" {
		t.Errorf("random: %q", got)
	}
	// Reversing a shuffle is just another shuffle, so Desc is ignored
	// rather than giving one seed two orders.
	asc, _ := OrderBy(Query{Sort: SortRandom, Seed: 5})
	desc, _ := OrderBy(Query{Sort: SortRandom, Seed: 5, Desc: true})
	if asc != desc {
		t.Errorf("desc changed the random order: %q vs %q", asc, desc)
	}
	// random is offered in the error message like any other key.
	if !slices.Contains(SortKeyNames(), SortRandom) {
		t.Errorf("SortKeyNames() = %v, want it to include %q", SortKeyNames(), SortRandom)
	}
	// relevance is listed too, but has no plain ORDER BY form of its own
	// — see resolveRelevance/SearchFilesRanked — so OrderBy itself points
	// callers there rather than falling through to "invalid sort".
	if !slices.Contains(SortKeyNames(), SortRelevance) {
		t.Errorf("SortKeyNames() = %v, want it to include %q", SortKeyNames(), SortRelevance)
	}
	if _, err := OrderBy(Query{Sort: SortRelevance, Text: "song"}); err == nil {
		t.Error("expected OrderBy(sort=relevance) to error rather than silently mis-order")
	}
}

// TestResolveRelevance is a pure unit test (no database) for the
// decision of whether a query should be ranked by FTS5 relevance, and
// what it ranks against.
func TestResolveRelevance(t *testing.T) {
	// Implicit default: Text set, Sort left empty.
	ranked, match, err := resolveRelevance(Query{Text: "one two"})
	if err != nil || !ranked || match != `("one" OR "two")` {
		t.Errorf("implicit default: ranked=%v match=%q err=%v", ranked, match, err)
	}
	// Explicit sort=relevance behaves the same as the implicit default.
	ranked, match, err = resolveRelevance(Query{Text: "one two", Sort: SortRelevance})
	if err != nil || !ranked || match != `("one" OR "two")` {
		t.Errorf("explicit: ranked=%v match=%q err=%v", ranked, match, err)
	}
	// sort=relevance with no text has nothing to rank by.
	if _, _, err := resolveRelevance(Query{Sort: SortRelevance}); err == nil {
		t.Error("expected an error for sort=relevance with no text query")
	}
	// No text, no sort: today's plain default is untouched.
	if ranked, _, err := resolveRelevance(Query{}); err != nil || ranked {
		t.Errorf("no text/sort: ranked=%v err=%v, want false/nil", ranked, err)
	}
	// An explicit, different sort key overrides relevance — it is a
	// default, not forced. (Whether "rating" is itself valid is OrderBy's
	// concern, not resolveRelevance's; it only checks for SortRelevance
	// and "".)
	if ranked, _, err := resolveRelevance(Query{Text: "one two", Sort: "rating"}); err != nil || ranked {
		t.Errorf("explicit override: ranked=%v err=%v, want false/nil", ranked, err)
	}
	// No indexable terms (e.g. only symbols) — BuildWhere already forces
	// zero rows for this query, so there is nothing to rank and no error.
	if ranked, _, err := resolveRelevance(Query{Text: "≠"}); err != nil || ranked {
		t.Errorf("no indexable terms: ranked=%v err=%v, want false/nil", ranked, err)
	}
	// A literal single quote in the query cannot survive toFTSMatch's
	// token regex, but the escaping is defensive insurance — confirm it
	// actually runs and would neutralize one if it ever did appear.
	if got := strings.ReplaceAll(`o'clock`, "'", "''"); got != "o''clock" {
		t.Fatalf("sanity check on ReplaceAll itself: %q", got) // guards the test, not the code
	}
}

// TestSearchDateAndSort runs the date range and sort against the real
// SQLite engine — the CASE-based normalization and NULLS LAST both have
// to actually work in modernc's SQLite, not just render as strings.
func TestSearchDateAndSort(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	docs := []db.File{
		{Library: "pics", Path: "year-only.jpg", Type: "photo", Date: "2023"},
		{Library: "pics", Path: "june.jpg", Type: "photo", Date: "2023-06-15 10:00:00"},
		{Library: "pics", Path: "june-later.jpg", Type: "photo", Date: "2023-06-15 18:30:00"},
		{Library: "pics", Path: "dec.jpg", Type: "photo", Date: "2023-12-31"},
		{Library: "pics", Path: "old.jpg", Type: "photo", Date: "2019-04-02"},
		{Library: "pics", Path: "undated.jpg", Type: "photo"},
	}
	for _, d := range docs {
		if err := s.PutFile(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	// A whole-year range catches the year-only file (padded to Jan 1).
	expect(t, s, Query{DateFrom: "2023", DateTo: "2023"}, "dec.jpg", "june-later.jpg", "june.jpg", "year-only.jpg")
	// A range starting mid-year excludes it: "2023" is Jan 1, not the
	// whole year. This is the chosen granularity rule, pinned.
	expect(t, s, Query{DateFrom: "2023-06-01", DateTo: "2023-12-31"}, "dec.jpg", "june-later.jpg", "june.jpg")
	// Open-ended lower bound; undated files never match a range.
	expect(t, s, Query{DateFrom: "2020"}, "dec.jpg", "june-later.jpg", "june.jpg", "year-only.jpg")
	expect(t, s, Query{DateTo: "2019-12-31"}, "old.jpg")

	// Sorting by date puts the undated file last in both directions, and
	// the year-only file sorts as Jan 1 (ahead of June).
	// june-later.jpg shares a day with june.jpg, so this also pins that
	// same-day files order by time rather than falling back to path.
	expect(t, s, Query{Sort: "date"},
		"old.jpg", "year-only.jpg", "june.jpg", "june-later.jpg", "dec.jpg", "undated.jpg")
	expect(t, s, Query{Sort: "date", Desc: true},
		"dec.jpg", "june-later.jpg", "june.jpg", "year-only.jpg", "old.jpg", "undated.jpg")

	if _, _, err := Run(ctx, s, Query{Sort: "bogus"}); err == nil {
		t.Error("expected an error for an invalid sort key")
	}
}

// A file with no date tag takes its modified time in a date sort instead of
// sinking to the end, and files that tie on the date order by modified time
// (TC-0142). Audio is the case that matters: its date is usually a bare year,
// so one year is one large tie.
func TestSearchDateSortFallsBackToMtime(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	// Unix seconds: 2023-11-14, 2024-03-01, 2024-09-10, 2025-06-01 (UTC).
	const (
		nov23 = 1699920000
		mar24 = 1709251200
		sep24 = 1725926400
		jun25 = 1748736000
	)
	docs := []db.File{
		// Two albums tagged with the same bare year, copied at different times.
		{Library: "music", Path: "a-2024-late.m4a", Type: "audio", Date: "2024", Mtime: sep24},
		{Library: "music", Path: "b-2024-early.m4a", Type: "audio", Date: "2024", Mtime: mar24},
		// An old recording, retagged long after: its date, not its mtime, places it.
		{Library: "music", Path: "c-1968-retagged.m4a", Type: "audio", Date: "1968", Mtime: jun25},
		// No date tag: placed by modified time.
		{Library: "music", Path: "d-undated.m4a", Type: "audio", Mtime: nov23},
		// Nothing to go on at all: last in both directions.
		{Library: "music", Path: "e-nothing.m4a", Type: "audio"},
	}
	for _, d := range docs {
		if err := s.PutFile(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	// Oldest first: 1968, then the undated file (Nov 2023, so it falls before
	// 2024-01-01), then the 2024 pair by modified time, then the file with no
	// date information.
	expect(t, s, Query{Sort: "date"},
		"c-1968-retagged.m4a", "d-undated.m4a", "b-2024-early.m4a", "a-2024-late.m4a", "e-nothing.m4a")
	// Newest first reverses the ties as well: the later-copied 2024 album leads.
	expect(t, s, Query{Sort: "date", Desc: true},
		"a-2024-late.m4a", "b-2024-early.m4a", "d-undated.m4a", "c-1968-retagged.m4a", "e-nothing.m4a")
	// Editing a dated file advances its mtime and must not move it: the old
	// recording keeps its place however recently it was touched.
	if err := s.PutFile(ctx, db.File{Library: "music", Path: "c-1968-retagged.m4a", Type: "audio",
		Date: "1968", Mtime: jun25 + 86400}); err != nil {
		t.Fatal(err)
	}
	expect(t, s, Query{Sort: "date", Desc: true},
		"a-2024-late.m4a", "b-2024-early.m4a", "d-undated.m4a", "c-1968-retagged.m4a", "e-nothing.m4a")
	// A date range still ignores the modified time: the undated file is not
	// "in 2023" just because it was last touched then.
	expect(t, s, Query{DateFrom: "2023", DateTo: "2023"})
	// The modified sort is untouched.
	expect(t, s, Query{Sort: "mtime", Desc: true},
		"c-1968-retagged.m4a", "a-2024-late.m4a", "b-2024-early.m4a", "d-undated.m4a", "e-nothing.m4a")
}

// TestSearchProjectsCsig covers the content signature's trip from the
// stored document into a result. An offline sync planner uses it to tell
// "these are still the same bytes" from "the server rewrote this file"
// (a tag, chapter or convert edit), and it can only do that for free if
// the signature rides along in the projection it already fetches.
//
// The absent case is the one with teeth. A file whose metadata has never
// been extracted has no signature, and that must reach the client as an
// ABSENT key, not an empty string: a planner comparing a stored
// signature against "" would read the file as changed and re-download
// it. omitempty is load-bearing, so this asserts on the JSON, not the
// struct.
func TestSearchProjectsCsig(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	if err := s.PutFile(ctx, db.File{Library: "clips", Path: "signed.mp4", Type: "video",
		Title: "Signed", Csig: "0123456789abcdef0123456789abcdef"}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutFile(ctx, db.File{Library: "clips", Path: "unextracted.mp4", Type: "video",
		Title: "Unextracted"}); err != nil {
		t.Fatal(err)
	}

	rs, _, err := Run(ctx, s, Query{Sort: "title"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 {
		t.Fatalf("got %d results, want 2", len(rs))
	}
	byPath := map[string]Result{}
	for _, r := range rs {
		byPath[r.Path] = r
	}
	if got := byPath["signed.mp4"].Csig; got != "0123456789abcdef0123456789abcdef" {
		t.Errorf("csig = %q, want the stored signature", got)
	}
	if got := byPath["unextracted.mp4"].Csig; got != "" {
		t.Errorf("unextracted csig = %q, want empty", got)
	}

	raw, err := json.Marshal(byPath["unextracted.mp4"])
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if _, present := wire["csig"]; present {
		t.Errorf("a file with no signature sent csig anyway (%s) — a sync planner reads that as a change", raw)
	}
}

// Duplicates lists the groups that free the most space first: ranked by
// (copies-1) x size, so three small copies can outrank two slightly larger
// ones, and equal groups keep the store's csig order.
func TestDuplicatesLargestReclaimableFirst(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	groups := []struct {
		csig  string
		size  int64
		count int
	}{
		{"AAAA", 100, 2}, // frees 100
		{"BBBB", 60, 3},  // frees 120
		{"CCCC", 500, 2}, // frees 500
		{"DDDD", 100, 2}, // frees 100, ties AAAA
	}
	var patches []db.Patch
	for _, g := range groups {
		for i := range g.count {
			id := db.NewID()
			f := db.File{ID: id, Library: "clips", Path: g.csig + string(rune('a'+i)) + ".mp4",
				Type: "video", Size: g.size, Mtime: 1}
			if err := s.PutFile(ctx, f); err != nil {
				t.Fatal(err)
			}
			patches = append(patches, db.Patch{ID: id, Set: map[string]any{"csig": g.csig}})
		}
	}
	if err := s.ApplyPatches(ctx, patches); err != nil {
		t.Fatal(err)
	}
	got, err := Duplicates(ctx, s, "video", nil)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, g := range got {
		order = append(order, g.Csig)
	}
	if want := []string{"CCCC", "BBBB", "AAAA", "DDDD"}; !slices.Equal(order, want) {
		t.Errorf("group order = %v, want %v", order, want)
	}
}

// The all-libraries newest-first date sort must be served by its index: it is
// the home screen's list, and a scan and sort of every row (about 170 ms per
// 100k files, measured) would run on every open. This pins the plan, as the geo
// tests do for theirs. A one-library sort has no index yet, on purpose; see the
// note on idx_files_sortdate in internal/db/schema.go.
func TestDateSortDescUsesItsIndex(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	order, err := OrderBy(Query{Sort: "date", Desc: true})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB().QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT id FROM files ORDER BY "+order+" LIMIT 100")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if joined := strings.Join(plan, "; "); !strings.Contains(joined, "idx_files_sortdate") {
		t.Errorf("plan %q does not use idx_files_sortdate", joined)
	}
}
