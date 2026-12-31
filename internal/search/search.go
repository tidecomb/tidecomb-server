// Package search queries the media database.
package search

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/keywords"
)

// Query describes one search. Zero-value fields are not filtered on;
// all filters are combined with AND.
type Query struct {
	ID              string    // exact file id; "" = no filter
	IDs             []string  // restrict to this set of file ids (empty = no filter)
	Library         string    // library id
	Libraries       []string  // restrict to this set of library ids (access control)
	Scope           []string  // restrict to this set of library ids (caller-requested)
	Kinds           []string  // restrict to these media kinds; see ValidKinds
	Text            string    // full-text query (FTS5 over all text fields)
	PathContains    string    // substring of path, or an ls-style glob (*, ?)
	PathPrefix      string    // directory prefix of path (tree navigation)
	Genre           string    // exact, case-insensitive
	Album           string    // exact, case-insensitive
	AlbumArtist     string    // exact, case-insensitive
	ArtistContains  string    // substring of artist
	CommentContains string    // substring of comment
	Keyword         string    // exact keyword(s), comma-separated; all must be present
	Codec           string    // primary codec(s), comma-separated; any may match, "-x" excludes x. See codecExpr
	MinRating       int       // 0 = no filter
	MinDuration     float64   // seconds; 0 = no filter (video/audio only)
	MaxDuration     float64   // seconds; 0 = no filter (video/audio only)
	HasGPS          bool      // restrict to photos carrying GPS coordinates
	HasChapters     bool      // restrict to files carrying at least one chapter mark
	HasSubtitles    bool      // restrict to files carrying at least one subtitle track
	BBox            []float64 // geographic bounding box [minLon,minLat,maxLon,maxLat]; empty = no filter
	DateFrom        string    // inclusive lower bound on capture date; "" = no filter
	DateTo          string    // inclusive upper bound on capture date; "" = no filter
	Missing         []string  // fields that must be unset; see MissingFields
	Sort            string    // sort key; "" = library then path. See SortKeys
	Desc            bool      // reverse the sort
	Seed            int64     // seed for Sort == "random"; ignored otherwise
	Limit           int       // 0 = no limit
	Offset          int       // documents to skip (pagination)
	WithKinds       bool      // also count the match per media kind; see Totals
}

// ValidKinds are the values accepted in Query.Kind — a file's own media
// kind, not a library type ("mixed" is a library type and never a file's
// kind, so it is not accepted here).
var ValidKinds = []string{"video", "photo", "audio"}

// MissingFields are the values accepted in Query.Missing. Each matches
// files where that field is absent.
//
// "cover" is different in shape from the rest: has_cover (schema.go) is a
// generated boolean, never NULL, so it matches on `= 0` rather than
// `IS NULL` — see the Missing switch below. Meaningful for video/audio
// only; a photo has no embedded-thumbnail concept and simply always
// matches it, same as "gps" always matching for a kind that never carries
// one.
var MissingFields = []string{
	"title", "artist", "album", "album_artist", "genre",
	"comment", "date", "catalog_number", "rating", "gps", "keywords", "cover",
}

// dateExpr normalizes the free-form `date` column to a comparable
// YYYY-MM-DD string. Capture dates are stored preserving whatever
// granularity the file carried — "2023", "2023-05", "2023-05-01" or a
// full "2023-05-01 12:30:00" timestamp — so a plain string comparison
// would be wrong: "2023" sorts before "2023-01-01" and would fall out of
// every range starting mid-year.
//
// A partial date is padded to the FIRST day of the period it names, so
// "2023" reads as 2023-01-01. That is the deliberate rule (over treating
// it as the whole year and matching on overlap): it is predictable and
// makes a partial date a single point, at the cost of year-only files
// sorting as if captured on New Year's Day.
//
// Values that are not date-shaped at all pass through their first 10
// characters and simply fail to match numeric ranges — capture dates come
// from free-form tags, so this stays best-effort rather than rejecting.
const dateExpr = `CASE
  WHEN date IS NULL THEN NULL
  WHEN length(date) = 4 THEN date || '-01-01'
  WHEN length(date) = 7 THEN date || '-01'
  ELSE substr(date,1,10)
END`

// The date sort key orders by the sort_date column (db.sortDateSQL), not by
// an expression written here. It pads partial dates the same way dateExpr
// does but keeps the full stored value rather than truncating to 10
// characters, so files captured on the same day still order by time of day,
// and a file with no date tag at all takes its modified time (TC-0142).
// Filtering stays on dateExpr: a date range wants day granularity and must not
// match a file by its mtime.
const dateSortColumn = "sort_date"

// sortTiebreak names a second key some sorts apply before the library/path
// tiebreaker. Music tags usually hold a bare year, so one year is one large
// tie; the modified time lists the newest-added first within it, and a file
// edited later moves only to the top of its own tie group.
var sortTiebreak = map[string]string{
	"date": "mtime",
}

// SortKeys are the accepted Query.Sort values, mapped to the SQL they
// order by. Only generated columns (plus the normalized date) are
// offered, so sorting stays index-friendly and no user string ever
// reaches the SQL text. Duration still lives inside the JSON document
// rather than in a column, so it is not sortable server-side yet.
var SortKeys = map[string]string{
	"path":         "path",
	"title":        "title",
	"artist":       "artist",
	"album":        "album",
	"album_artist": "album_artist",
	"genre":        "genre",
	"date":         dateSortColumn,
	"rating":       "rating",
	"mtime":        "mtime",
	"size":         "size",
}

// SortRandom is the sort key for a seeded shuffle. It is not a column,
// so it is not in SortKeys: the ordering expression is a function of the
// record id and Query.Seed, and OrderBy handles it separately. The same
// seed always yields the same order, which is what lets a shuffled
// session page and resume without materializing the order anywhere —
// see db.ShuffleKey.
const SortRandom = "random"

// SortRelevance is the sort key for full-text relevance ranking (FTS5
// bm25()). Like SortRandom it is not in SortKeys: its expression depends
// on Query.Text, not a static column. Unlike every other sort key, it is
// never turned into a plain ORDER BY string by OrderBy — see
// resolveRelevance and SearchFilesRanked, which Run uses instead — because
// the fast SQL shape for it needs a JOIN, not just an ORDER BY clause (see
// resolveRelevance's doc comment for why). It is also the IMPLICIT default
// whenever Query.Text is set and Sort is left empty. Requesting it
// explicitly with no Text is rejected: there is nothing to rank by.
const SortRelevance = "relevance"

// relevanceWeights are the bm25() column weights, one per files_fts
// column in its declared order — title, artist, album, album_artist,
// genre, comment, date, catalog_number, path, keywords_text (see
// ftsSchemaSQL in internal/db/schema.go). Title and artist are the
// fields most searches are "about" and dominate; album/album_artist
// follow. `path` sits at the same tier as artist rather than down with
// comment/date: many files — photos especially — carry none of the tag
// fields at all, so the filename is often the ONLY searchable text and
// functions as the file's title, not an incidental mention.
// keywords_text (user-curated tags) ranks above genre/comment;
// date/catalog_number are rarely why a term was typed and sit lowest.
const relevanceWeights = "5.0,4.0,3.0,3.0,1.5,1.0,0.5,0.5,4.0,2.0"

// resolveRelevance decides whether q should be ordered by FTS5 bm25
// relevance instead of OrderBy's usual library/path (or explicit Sort)
// order — implicitly, when Text is set and Sort is left empty, or
// explicitly via Sort == SortRelevance — and if so returns the FTS5 MATCH
// expression to rank against, already escaped for safe inlining as a SQL
// string literal in SearchFilesRanked's query (doubling any ' as
// defensive insurance; toFTSMatch's token regex, [\p{L}\p{N}]+, already
// guarantees its output can never contain one).
//
// ranked=false covers every other case, including "no indexable terms in
// Text" (BuildWhere already forces zero rows for that query — see
// toFTSMatch's "" return — so plain library/path ordering from OrderBy is
// simpler and just as correct there) and a non-text query with no
// explicit Sort (today's existing default, unchanged).
//
// Run calls this BEFORE OrderBy and branches on the result to pick
// between SearchFiles and SearchFilesRanked, rather than folding
// relevance into OrderBy's own string, because the fast SQL for it needs
// a JOIN in FROM: files_fts and files share several column names (title,
// artist, album, ... — see ftsSchemaSQL/filesTableSQL in
// internal/db/schema.go), and BuildWhere emits those unqualified, so
// joining files_fts itself into the query would make every one of those
// references ambiguous. SearchFilesRanked sidesteps that by joining to a
// derived subquery exposing only an aliased rowid and score, not
// files_fts's raw columns — see its doc comment. (An earlier version of
// this fix scored relevance via a correlated scalar subquery inside a
// plain ORDER BY, needing no JOIN at all — but it took over a minute per
// page at 100k rows in testing, ~1000x slower than the JOIN shape, so it
// was not shipped.)
func resolveRelevance(q Query) (ranked bool, match string, err error) {
	switch {
	case q.Sort == SortRelevance:
		if q.Text == "" {
			return false, "", fmt.Errorf("sort=%s requires a text query (q)", SortRelevance)
		}
	case q.Sort == "" && q.Text != "":
		// implicit default
	default:
		return false, "", nil
	}
	m := toFTSMatch(q.Text)
	if m == "" {
		return false, "", nil
	}
	return true, strings.ReplaceAll(m, "'", "''"), nil
}

// OrderBy renders the ORDER BY clause (without the keyword) for a query.
// It is built purely from the SortKeys allow-list — Query.Sort is never
// interpolated — and always ends in a stable library/path tiebreaker so
// paging cannot repeat or skip rows when the sort key ties. Files
// missing the sort field sort last in both directions.
//
// Relevance ordering (SortRelevance, or the implicit default when Text is
// set and Sort is empty) is NOT handled here — see resolveRelevance. Run
// checks that first and, when it applies, calls SearchFilesRanked instead
// of OrderBy+SearchFiles.
func OrderBy(q Query) (string, error) {
	if q.Sort == SortRelevance {
		// A caller reaching OrderBy directly with this (Run never does —
		// it branches on resolveRelevance first) gets a clear pointer
		// rather than falling through to the generic "invalid sort"
		// below, which would be confusing given SortKeyNames() does list
		// "relevance" as accepted.
		return "", fmt.Errorf("sort=%s has no plain ORDER BY form; call search.Run, which resolves it via SearchFilesRanked", SortRelevance)
	}
	if q.Sort == "" {
		if q.Desc {
			return "library DESC, path DESC", nil
		}
		return "library, path", nil
	}
	if q.Sort == SortRandom {
		// Query.Seed is an int64 formatted by strconv, so this stays as
		// free of user text as the allow-list branch below. Desc is
		// ignored on purpose: the reverse of a shuffle is just another
		// shuffle, and honouring it would give the same set two orders
		// under one seed.
		return db.ShuffleFunc + "(id, " + strconv.FormatInt(q.Seed, 10) + "), library, path", nil
	}
	expr, ok := SortKeys[q.Sort]
	if !ok {
		return "", fmt.Errorf("invalid sort %q; want one of %s", q.Sort, strings.Join(SortKeyNames(), ", "))
	}
	dir := ""
	if q.Desc {
		dir = " DESC"
	}
	out := expr + dir + " NULLS LAST"
	if tb, ok := sortTiebreak[q.Sort]; ok {
		out += ", " + tb + dir + " NULLS LAST"
	}
	return out + ", library, path", nil
}

// SortKeyNames lists the valid sort keys in a stable order (map
// iteration is random, and error messages should not be).
func SortKeyNames() []string {
	names := make([]string, 0, len(SortKeys)+2)
	for k := range SortKeys {
		names = append(names, k)
	}
	names = append(names, SortRandom, SortRelevance)
	slices.Sort(names)
	return names
}

// normalizeDateBound validates a user-supplied YYYY, YYYY-MM or
// YYYY-MM-DD bound and expands it to a full date. A partial bound covers
// the whole period it names, so it is padded to that period's first day
// for a lower bound and its last day for an upper one — "--date-to 2023"
// therefore includes all of 2023 rather than only New Year's Day.
func normalizeDateBound(s string, upper bool) (string, error) {
	switch len(s) {
	case 4: // YYYY
		t, err := time.Parse("2006", s)
		if err != nil {
			return "", fmt.Errorf("invalid date %q; want YYYY, YYYY-MM or YYYY-MM-DD", s)
		}
		if upper {
			return t.AddDate(1, 0, -1).Format("2006-01-02"), nil
		}
		return t.Format("2006-01-02"), nil
	case 7: // YYYY-MM
		t, err := time.Parse("2006-01", s)
		if err != nil {
			return "", fmt.Errorf("invalid date %q; want YYYY, YYYY-MM or YYYY-MM-DD", s)
		}
		if upper {
			return t.AddDate(0, 1, -1).Format("2006-01-02"), nil
		}
		return t.Format("2006-01-02"), nil
	case 10: // YYYY-MM-DD
		t, err := time.Parse("2006-01-02", s)
		if err != nil {
			return "", fmt.Errorf("invalid date %q; want YYYY, YYYY-MM or YYYY-MM-DD", s)
		}
		return t.Format("2006-01-02"), nil
	}
	return "", fmt.Errorf("invalid date %q; want YYYY, YYYY-MM or YYYY-MM-DD", s)
}

// gpsExpr, gpsLonExpr and gpsLatExpr are the generated columns holding a
// file's capture coordinates, pulled out of the GeoJSON point in doc.gps.
// All three read NULL for a file with no coordinates, so a range predicate
// over them also implies "has GPS".
//
// They were json_extract expressions until 2026-08-25. Promoting them made
// a bounding box an index seek instead of a full scan with three
// json_extract per row -- 42.8 ms over 50k files, the most expensive
// predicate shape the system had. Location is a shared top-level field:
// photo and video both carry it.
//
// One fractional change came with the promotion, recorded rather than left
// to be discovered. gpsExpr used to test the whole $.gps object, so a
// document carrying a malformed point -- the key present with no usable
// coordinates -- would read non-null; it now reads null, because the
// latitude does. fieldSet.putLocation (internal/scan/metadata.go) writes a
// complete {Type, Coordinates} or unsets the key outright, so no document
// this scanner produces can be in that state. It matters only to
// missing=gps, and only for a document no writer here can create.
const gpsExpr = `gps_lat`

const (
	gpsLonExpr = `gps_lon`
	gpsLatExpr = `gps_lat`
)

// durationExpr is a file's playback length in seconds. Duration lives in
// the JSON doc (never a generated column, so it is filterable but not
// sortable — see SortKeys), one per file under the kind-named subdocument;
// video and audio are mutually exclusive, so COALESCE picks whichever is
// present. A photo has neither key, so this reads NULL and any comparison
// against it is not true — a duration filter therefore excludes photos
// without an explicit type clause.
const durationExpr = `COALESCE(json_extract(doc,'$.video.duration'), json_extract(doc,'$.audio.duration'))`

// codecExpr is a file's primary codec: a video's video codec, an audio
// file's audio codec (photos have none). Like durationExpr it reads the
// document directly rather than a generated column — an occasional
// filter, so a scan of the match set is an acceptable price for no
// schema change. Values are ffprobe codec_name strings, stored as-is.
const codecExpr = `COALESCE(json_extract(doc,'$.video.video_codec'), json_extract(doc,'$.audio.audio_codec'))`

// codecAliases maps the names people say to the ffprobe codec_name the
// index stores, so "h265" finds what ffprobe calls "hevc".
var codecAliases = map[string]string{
	"h265": "hevc", "h.265": "hevc", "x265": "hevc",
	"h.264": "h264", "x264": "h264", "avc": "h264",
}

// codecValues splits a comma-separated codec filter into normalized,
// de-duplicated ffprobe names (lowercased, aliases resolved): plain values
// into include, "-"-prefixed ones into exclude.
func codecValues(s string) (include, exclude []string) {
	for _, v := range strings.Split(s, ",") {
		v = strings.ToLower(strings.TrimSpace(v))
		neg := strings.HasPrefix(v, "-")
		if neg {
			v = strings.TrimSpace(v[1:])
		}
		if v == "" {
			continue
		}
		if a, ok := codecAliases[v]; ok {
			v = a
		}
		dst := &include
		if neg {
			dst = &exclude
		}
		if !slices.Contains(*dst, v) {
			*dst = append(*dst, v)
		}
	}
	return include, exclude
}

// Result is one matching file with all stored metadata. Pointer fields
// are nil when the value is not set.
type Result struct {
	ID      string `json:"id" yaml:"id"`
	Library string `json:"library" yaml:"library"`
	Path    string `json:"path" yaml:"path"`
	Type    string `json:"type" yaml:"type"` // "video" | "photo" | "audio"
	Size    int64  `json:"size" yaml:"size"`
	Mtime   int64  `json:"mtime" yaml:"mtime"` // file modification time, unix seconds
	// Csig is the bounded content signature (internal/scan/csig.go). It
	// rides along in the projection because it is already on the decoded
	// document, so it costs nothing here and saves an offline client a
	// request per file: a sync planner compares the csig it stored against
	// the one in this response to tell "still the same bytes" from "the
	// server rewrote this file" — a tag, chapter or convert edit — without
	// fetching /files/{id}/raw for every candidate. Empty until a file's
	// metadata has been extracted at least once.
	Csig          string   `json:"csig,omitempty" yaml:"csig,omitempty"`
	Title         *string  `json:"title,omitempty" yaml:"title,omitempty"`
	Artist        *string  `json:"artist,omitempty" yaml:"artist,omitempty"`
	Album         *string  `json:"album,omitempty" yaml:"album,omitempty"`
	AlbumArtist   *string  `json:"album_artist,omitempty" yaml:"album_artist,omitempty"`
	Genre         *string  `json:"genre,omitempty" yaml:"genre,omitempty"`
	Comment       *string  `json:"comment,omitempty" yaml:"comment,omitempty"`
	Date          *string  `json:"date,omitempty" yaml:"date,omitempty"`
	CatalogNumber *string  `json:"catalog_number,omitempty" yaml:"catalog_number,omitempty"`
	Rating        *int     `json:"rating,omitempty" yaml:"rating,omitempty"`
	Keywords      []string `json:"keywords,omitempty" yaml:"keywords,omitempty"`
	Duration      *float64 `json:"duration,omitempty" yaml:"duration,omitempty"`
	Width         *int     `json:"width,omitempty" yaml:"width,omitempty"`
	Height        *int     `json:"height,omitempty" yaml:"height,omitempty"`
	VideoCodec    *string  `json:"video_codec,omitempty" yaml:"video_codec,omitempty"`
	AudioCodec    *string  `json:"audio_codec,omitempty" yaml:"audio_codec,omitempty"`
	Bitrate       *int64   `json:"bitrate,omitempty" yaml:"bitrate,omitempty"`
	// PixFmt is the video's ffprobe pixel format, video only. A device needs
	// it to tell a 10-bit or 4:2:2 picture, which its decoder for the codec
	// may not take, from an ordinary one. nil when the record has none.
	PixFmt *string `json:"pix_fmt,omitempty" yaml:"pix_fmt,omitempty"`
	// Rotation is the clockwise turn (90, 180 or 270) a player must apply to
	// show a video upright: a phone clip keeps landscape pixels plus a flag.
	// Width and height stay the coded size. nil when the video needs none or
	// the record predates the field.
	Rotation   *int      `json:"rotation,omitempty" yaml:"rotation,omitempty"`
	Camera     *string   `json:"camera,omitempty" yaml:"camera,omitempty"`
	GPSLat     *float64  `json:"gps_lat,omitempty" yaml:"gps_lat,omitempty"`
	GPSLon     *float64  `json:"gps_lon,omitempty" yaml:"gps_lon,omitempty"`
	Altitude   *float64  `json:"altitude,omitempty" yaml:"altitude,omitempty"`
	Direction  *float64  `json:"direction,omitempty" yaml:"direction,omitempty"`
	Accuracy   *float64  `json:"accuracy,omitempty" yaml:"accuracy,omitempty"`
	Place      *db.Place `json:"place,omitempty" yaml:"place,omitempty"`
	SampleRate *int      `json:"sample_rate,omitempty" yaml:"sample_rate,omitempty"`
	Channels   *int      `json:"channels,omitempty" yaml:"channels,omitempty"`
	Track      *int      `json:"track,omitempty" yaml:"track,omitempty"`
	// CoverStream is the ffprobe stream index of an embedded cover-art
	// video stream, video only; nil = no embedded cover. See
	// db.VideoMeta.CoverStream.
	CoverStream *int `json:"cover_stream,omitempty" yaml:"cover_stream,omitempty"`
	// HasCover reports embedded artwork on an audio file. See
	// db.AudioMeta.HasCover — never false, only ever present when true.
	HasCover bool `json:"has_cover,omitempty" yaml:"has_cover,omitempty"`
	// Loudness is an audio file's measured loudness, nil until it has been
	// measured. See db.Loudness.
	Loudness *db.Loudness `json:"loudness,omitempty" yaml:"loudness,omitempty"`

	Chapters  []db.Chapter       `json:"chapters,omitempty" yaml:"chapters,omitempty"`
	Subtitles []db.SubtitleTrack `json:"subtitles,omitempty" yaml:"subtitles,omitempty"`

	// VariantExt/VariantSize describe a downsized copy of this file a sync
	// should fetch instead of the original — populated only by
	// GET /collections/{id}/items on an audio or mixed collection with a
	// sync_max_bitrate cap, and only for a member whose own Bitrate exceeds
	// it (internal/synccap.ShouldTranscode). Absent means "sync the
	// original": no cap applies, this file already fits under it, or its
	// bitrate isn't known yet — never guess. A synced copy's filename must
	// come from VariantExt, not this path's own extension (a FLAC re-encoded
	// to AAC keeps its .flac name otherwise, and would not play), and
	// VariantSize, not Size, is the actual download size to plan a sync
	// around.
	VariantExt  *string `json:"variant_ext,omitempty" yaml:"variant_ext,omitempty"`
	VariantSize *int64  `json:"variant_size,omitempty" yaml:"variant_size,omitempty"`
}

// DuplicateGroup is a set of files that share one content signature —
// exact duplicates. Csig is the shared signature; Files are its members
// (two or more), in the store's order (library then path). Duplicates
// returns groups largest Reclaimable first, so cleanup starts where it
// frees the most.
type DuplicateGroup struct {
	Csig  string   `json:"csig"`
	Files []Result `json:"files"`
}

// Duplicates returns the exact-duplicate groups for one media kind,
// scoped to the given libraries (nil = no restriction — see
// db.DuplicateFiles). It folds the store's csig-ordered member rows into
// groups and flattens each member into the API Result shape used
// elsewhere, so a duplicate row renders exactly like a search result.
func Duplicates(ctx context.Context, s *db.Store, kind string, libraries []string) ([]DuplicateGroup, error) {
	members, err := s.DuplicateFiles(ctx, kind, libraries)
	if err != nil {
		return nil, err
	}
	var groups []DuplicateGroup
	for i := range members {
		m := &members[i]
		res := toResult(&m.File)
		if n := len(groups); n > 0 && groups[n-1].Csig == m.Csig {
			groups[n-1].Files = append(groups[n-1].Files, res)
			continue
		}
		groups = append(groups, DuplicateGroup{Csig: m.Csig, Files: []Result{res}})
	}
	slices.SortStableFunc(groups, func(a, b DuplicateGroup) int {
		return cmp.Compare(b.Reclaimable(), a.Reclaimable())
	})
	return groups, nil
}

// Reclaimable is the space deleting all but one copy would free. The csig
// folds in the exact size, so every member is the same size.
func (g DuplicateGroup) Reclaimable() int64 {
	if len(g.Files) < 2 {
		return 0
	}
	return g.Files[0].Size * int64(len(g.Files)-1)
}

// BuildWhere translates a Query into a SQL WHERE fragment (over the
// files table's generated columns) plus its bound arguments. It is pure
// (no DB access) so it can be unit-tested directly. An empty Query
// yields ("", nil) — match everything.
func BuildWhere(q Query) (string, []any, error) {
	var clauses []string
	var args []any
	add := func(sql string, a ...any) {
		clauses = append(clauses, sql)
		args = append(args, a...)
	}

	if q.ID != "" {
		add("id = ?", q.ID)
	}
	if len(q.IDs) > 0 {
		add("id IN ("+placeholders(len(q.IDs))+")", toAny(q.IDs)...)
	}
	if q.Library != "" {
		add("library = ?", q.Library)
	}
	if len(q.Libraries) > 0 {
		add("library IN ("+placeholders(len(q.Libraries))+")", toAny(q.Libraries)...)
	}
	// Scope is the caller's requested library set and is deliberately a
	// separate field from Libraries, which is access control. They AND, so
	// a saved search naming a library the viewer has since lost access to
	// narrows to nothing rather than widening — which is the safe
	// direction, and is not something one shared field could guarantee.
	if len(q.Scope) > 0 {
		add("library IN ("+placeholders(len(q.Scope))+")", toAny(q.Scope)...)
	}
	if len(q.Kinds) > 0 {
		for _, k := range q.Kinds {
			if !slices.Contains(ValidKinds, k) {
				return "", nil, fmt.Errorf("unknown kind %q (supported: %s)",
					k, strings.Join(ValidKinds, ", "))
			}
		}
		// The type column is generated from doc.type, which holds the
		// file's own kind — a mixed library has all three in one library.
		add("type IN ("+placeholders(len(q.Kinds))+")", toAny(q.Kinds)...)
	}
	if q.Text != "" {
		if match := toFTSMatch(q.Text); match != "" {
			add("rowid IN (SELECT rowid FROM files_fts WHERE files_fts MATCH ?)", match)
		} else {
			// The query had no indexable terms — e.g. only symbols like
			// "≠" (no \p{L}/\p{N} to extract), or only negated terms with
			// nothing positive to subtract from. FTS5 errors on an empty
			// MATCH string, and nothing could match anyway, so force zero
			// rows instead of a query-crashing syntax error.
			add("0")
		}
	}
	if q.PathContains != "" {
		if strings.ContainsAny(q.PathContains, "*?") {
			// ls-style glob: match the whole relative path against the
			// translated pattern. SQLite LIKE is ASCII case-insensitive, so
			// "*.png" also finds ".PNG" for free.
			add(`path LIKE ? ESCAPE '\'`, globToLike(q.PathContains))
		} else {
			add(`path LIKE '%'||?||'%' ESCAPE '\'`, likeEscape(q.PathContains))
		}
	}
	if q.PathPrefix != "" {
		// Case-sensitive directory prefix (paths are case-sensitive).
		prefix := strings.TrimSuffix(q.PathPrefix, "/") + "/"
		add("substr(path, 1, length(?)) = ?", prefix, prefix)
	}
	if q.Genre != "" {
		add("genre = ? COLLATE NOCASE", q.Genre)
	}
	if q.Album != "" {
		add("album = ? COLLATE NOCASE", q.Album)
	}
	if q.AlbumArtist != "" {
		add("album_artist = ? COLLATE NOCASE", q.AlbumArtist)
	}
	if q.ArtistContains != "" {
		add(`artist LIKE '%'||?||'%' ESCAPE '\'`, likeEscape(q.ArtistContains))
	}
	if q.CommentContains != "" {
		add(`comment LIKE '%'||?||'%' ESCAPE '\'`, likeEscape(q.CommentContains))
	}
	// Exact keyword match against the indexed file_keywords table. The query
	// term is normalized the same way stored keywords are (lowercased), so
	// matching is case-insensitive without a per-row collation. Several
	// comma-separated keywords AND together — all must be present.
	for _, kw := range keywords.Split(q.Keyword) {
		add("id IN (SELECT file_id FROM file_keywords WHERE keyword = ?)", kw)
	}
	// Codec: any of the listed values matches (OR, unlike keywords — a
	// file has one primary codec, so AND would always be empty), and a
	// "-" value excludes. A file with no codec (a photo) is NULL here and
	// matches neither form: "-hevc" means "has a codec, and not hevc".
	include, exclude := codecValues(q.Codec)
	if len(include) > 0 {
		add("lower("+codecExpr+") IN ("+placeholders(len(include))+")", toAny(include)...)
	}
	if len(exclude) > 0 {
		add("lower("+codecExpr+") NOT IN ("+placeholders(len(exclude))+")", toAny(exclude)...)
	}
	if q.MinRating > 0 {
		add("rating >= ?", q.MinRating)
	}
	if q.HasGPS {
		add(gpsExpr + " IS NOT NULL")
	}
	if q.HasChapters {
		add("has_chapters = 1")
	}
	if q.HasSubtitles {
		add("has_subtitles = 1")
	}
	if len(q.BBox) > 0 {
		if len(q.BBox) != 4 {
			return "", nil, fmt.Errorf("bbox needs 4 values [minLon,minLat,maxLon,maxLat], got %d", len(q.BBox))
		}
		minLon, minLat, maxLon, maxLat := q.BBox[0], q.BBox[1], q.BBox[2], q.BBox[3]
		if minLon > maxLon {
			// A box with minLon > maxLon straddles the ±180° antimeridian;
			// supporting it means splitting into two OR'd ranges. Rare for a
			// personal library — reject clearly rather than silently return
			// the inverted (empty) range.
			return "", nil, fmt.Errorf("bbox crossing the antimeridian is not supported (minLon %g > maxLon %g)", minLon, maxLon)
		}
		if minLat > maxLat {
			return "", nil, fmt.Errorf("bbox minLat %g exceeds maxLat %g", minLat, maxLat)
		}
		// BETWEEN yields NULL (not true) for un-geotagged files, so this
		// also excludes photos with no coordinates.
		add(gpsLonExpr+" BETWEEN ? AND ?", minLon, maxLon)
		add(gpsLatExpr+" BETWEEN ? AND ?", minLat, maxLat)
	}
	// Capture-date range. Both bounds are inclusive and independent, so
	// either end alone is an open-ended range. A file with no date is
	// NULL here and matches neither bound — setting a range hides
	// undated files, which is what "taken between X and Y" means.
	if q.DateFrom != "" || q.DateTo != "" {
		from, to := q.DateFrom, q.DateTo
		if from != "" {
			v, err := normalizeDateBound(from, false)
			if err != nil {
				return "", nil, err
			}
			from = v
		}
		if to != "" {
			v, err := normalizeDateBound(to, true)
			if err != nil {
				return "", nil, err
			}
			to = v
		}
		if from != "" && to != "" && from > to {
			return "", nil, fmt.Errorf("date_from %s is after date_to %s", from, to)
		}
		if from != "" {
			add("("+dateExpr+") >= ?", from)
		}
		if to != "" {
			add("("+dateExpr+") <= ?", to)
		}
	}
	// Duration range (seconds), video/audio only. Both bounds are
	// inclusive and independent; either alone is open-ended. Photos and
	// zero-length files read NULL and match neither bound.
	if q.MinDuration > 0 && q.MaxDuration > 0 && q.MinDuration > q.MaxDuration {
		return "", nil, fmt.Errorf("min_duration %g is after max_duration %g", q.MinDuration, q.MaxDuration)
	}
	if q.MinDuration > 0 {
		add("("+durationExpr+") >= ?", q.MinDuration)
	}
	if q.MaxDuration > 0 {
		add("("+durationExpr+") <= ?", q.MaxDuration)
	}
	for _, field := range q.Missing {
		switch field {
		case "title", "artist", "album", "album_artist", "genre",
			"comment", "date", "catalog_number", "rating":
			add(field + " IS NULL")
		case "gps":
			add(gpsExpr + " IS NULL")
		case "keywords":
			// Untagged = no rows in the keyword index (also covers an empty
			// array, which contributes none).
			add("id NOT IN (SELECT file_id FROM file_keywords)")
		case "cover":
			// has_cover is a generated boolean, never NULL — 0 is "missing"
			// here, not IS NULL like every other field in this switch.
			add("has_cover = 0")
		default:
			return "", nil, fmt.Errorf("unknown --missing field %q (supported: %s)",
				field, strings.Join(MissingFields, ", "))
		}
	}
	return strings.Join(clauses, " AND "), args, nil
}

// Totals reports how big the match is, independent of the page returned.
type Totals struct {
	// Total is the full match count, for pagination.
	Total int64
	// Kinds counts the match per media kind, and is nil unless the
	// query asked for it (Query.WithKinds). Kinds with no matches are
	// absent, so presence in the map is the answer to "is there any
	// audio in this view?" — which is all a caller needs to decide
	// whether to offer an action for that kind.
	Kinds map[string]int64
}

// Run executes the query and returns the page of results plus the match
// totals.
func Run(ctx context.Context, s *db.Store, q Query) ([]Result, Totals, error) {
	var totals Totals
	where, args, err := BuildWhere(q)
	if err != nil {
		return nil, totals, err
	}
	ranked, match, err := resolveRelevance(q)
	if err != nil {
		return nil, totals, err
	}
	// One count query either way: the per-kind breakdown sums to the
	// same total, it just costs a json_extract per matching row, so it
	// is only run when the caller asked for it. Ranked or not, the
	// matched set is identical (both read the same where/args), so the
	// count is unaffected by which of the two branches below runs.
	if q.WithKinds {
		totals.Kinds, totals.Total, err = s.CountFilesByKind(ctx, where, args)
	} else {
		totals.Total, err = s.CountFiles(ctx, where, args)
	}
	if err != nil {
		return nil, totals, err
	}
	var docs []db.File
	if ranked {
		docs, err = s.SearchFilesRanked(ctx, where, args, match, relevanceWeights, q.Desc, q.Limit, q.Offset)
	} else {
		var order string
		order, err = OrderBy(q)
		if err != nil {
			return nil, totals, err
		}
		docs, err = s.SearchFiles(ctx, where, args, order, q.Limit, q.Offset)
	}
	if err != nil {
		return nil, totals, err
	}
	results := make([]Result, len(docs))
	for i := range docs {
		results[i] = toResult(&docs[i])
	}
	return results, totals, nil
}

// ftsToken matches a run of letters/digits (a searchable term core).
var ftsToken = regexp.MustCompile(`[\p{L}\p{N}]+`)

// toFTSMatch translates the advertised search syntax — space-separated
// whole words (OR), "quoted phrases", -negation, and trailing-* prefix
// — into an FTS5 MATCH expression. Non-word characters inside a word
// split it into a phrase (IMG_0273 → "IMG 0273"), so
// mixed input is always safe; a query with no extractable terms at all
// (e.g. only symbols, or only negation) returns "" — callers must not
// pass that to MATCH (FTS5 errors on an empty expression) and should
// treat it as "no terms to match" instead. Positive terms are OR'd,
// negatives excluded with NOT.
func toFTSMatch(text string) string {
	var pos, neg []string
	// Pull out "quoted phrases" first.
	rest := regexp.MustCompile(`"[^"]*"`).ReplaceAllStringFunc(text, func(ph string) string {
		toks := ftsToken.FindAllString(ph, -1)
		if len(toks) > 0 {
			pos = append(pos, `"`+strings.Join(toks, " ")+`"`)
		}
		return " "
	})
	for _, raw := range strings.Fields(rest) {
		negate := strings.HasPrefix(raw, "-")
		prefix := strings.HasSuffix(raw, "*")
		toks := ftsToken.FindAllString(raw, -1)
		if len(toks) == 0 {
			continue
		}
		// A word the tokenizer splits into several runs (IMG_0273,
		// IMG_0273.HEIC, 2024-06-01) is a phrase of all of them: that is
		// exactly how unicode61 indexed the same text, so it matches the
		// run of adjacent tokens rather than just the first one — which
		// for a camera filename was "IMG", i.e. every photo.
		term := `"` + strings.Join(toks, " ") + `"`
		if prefix {
			term += "*"
		}
		if negate {
			neg = append(neg, term)
		} else {
			pos = append(pos, term)
		}
	}
	var b strings.Builder
	if len(pos) == 1 {
		b.WriteString(pos[0])
	} else if len(pos) > 1 {
		b.WriteString("(" + strings.Join(pos, " OR ") + ")")
	}
	for _, n := range neg {
		if b.Len() == 0 {
			// Only-negation query: no positive to subtract from.
			continue
		}
		b.WriteString(" NOT " + n)
	}
	return b.String()
}

// toResult flattens a stored document into the API result shape.
func toResult(f *db.File) Result {
	r := Result{
		ID:            f.ID,
		Library:       f.Library,
		Path:          f.Path,
		Type:          f.Type,
		Size:          f.Size,
		Mtime:         f.Mtime,
		Csig:          f.Csig,
		Title:         strp(f.Title),
		Artist:        strp(f.Artist),
		Album:         strp(f.Album),
		AlbumArtist:   strp(f.AlbumArtist),
		Genre:         strp(f.Genre),
		Comment:       strp(f.Comment),
		Date:          strp(f.Date),
		CatalogNumber: strp(f.CatalogNumber),
		Rating:        f.Rating,
		Keywords:      f.Keywords,
		Width:         intp(f.Width),
		Height:        intp(f.Height),
		Altitude:      f.Altitude,
		Direction:     f.Direction,
		Accuracy:      f.Accuracy,
	}
	if g := f.GPS; g != nil && len(g.Coordinates) == 2 {
		lon, lat := g.Coordinates[0], g.Coordinates[1]
		r.GPSLon, r.GPSLat = &lon, &lat
	}
	r.Place = f.Place
	switch {
	case f.Video != nil:
		r.Duration = f64p(f.Video.Duration)
		r.VideoCodec = strp(f.Video.VideoCodec)
		r.AudioCodec = strp(f.Video.AudioCodec)
		r.Bitrate = i64p(f.Video.Bitrate)
		r.PixFmt = strp(f.Video.PixFmt)
		r.Rotation = intp(f.Video.Rotation)
		r.Chapters = f.Video.Chapters
		r.Subtitles = f.Video.Subtitles
		r.CoverStream = f.Video.CoverStream
	case f.Audio != nil:
		r.Duration = f64p(f.Audio.Duration)
		r.AudioCodec = strp(f.Audio.AudioCodec)
		r.Bitrate = i64p(f.Audio.Bitrate)
		r.SampleRate = intp(f.Audio.SampleRate)
		r.Channels = intp(f.Audio.Channels)
		r.Track = intp(f.Audio.Track)
		r.Subtitles = f.Audio.Subtitles
		r.HasCover = f.Audio.HasCover
	}
	if f.Photo != nil {
		r.Camera = strp(f.Photo.Camera)
	}
	r.Loudness = f.Loudness
	return r
}

// likeEscape escapes LIKE wildcards so user input matches literally
// (paired with ESCAPE '\').
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// globToLike turns an ls-style glob (*, ?) into a LIKE pattern, escaping the
// LIKE metacharacters (% _) that appear literally in the input first so only
// the glob wildcards stay live. * matches across path separators, so a bare
// "*.png" finds files anywhere in the library. Paired with ESCAPE '\'.
func globToLike(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
	s = strings.ReplaceAll(s, "*", "%")
	s = strings.ReplaceAll(s, "?", "_")
	return s
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func strp(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func intp(v int) *int {
	if v == 0 {
		return nil
	}
	return &v
}

func i64p(v int64) *int64 {
	if v == 0 {
		return nil
	}
	return &v
}

func f64p(v float64) *float64 {
	if v == 0 {
		return nil
	}
	return &v
}
