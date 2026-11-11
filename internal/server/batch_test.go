package server

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"
)

func strp(s string) *string { return &s }
func intp(i int) *int       { return &i }

func TestUpdateFromPatch(t *testing.T) {
	// Set genre + rating; other fields nil (untouched) must be absent.
	set, unset := updateFromPatch(tagPatch{Genre: strp("AA"), Rating: intp(4)})
	wantSet := map[string]any{"genre": "AA", "rating": 4}
	if !reflect.DeepEqual(set, wantSet) {
		t.Errorf("set: want %v, got %v", wantSet, set)
	}
	if len(unset) != 0 {
		t.Errorf("unset: want empty, got %v", unset)
	}

	// Empty string clears (unset); rating 0 clears the rating.
	set, unset = updateFromPatch(tagPatch{Genre: strp(""), Rating: intp(0)})
	if len(set) != 0 {
		t.Errorf("set: want empty, got %v", set)
	}
	sort.Strings(unset)
	wantUnset := []string{"genre", "rating"}
	if !reflect.DeepEqual(unset, wantUnset) {
		t.Errorf("unset: want %v, got %v", wantUnset, unset)
	}

	// No fields -> no changes.
	set, unset = updateFromPatch(tagPatch{})
	if len(set) != 0 || len(unset) != 0 {
		t.Errorf("empty patch: want no changes, got set=%v unset=%v", set, unset)
	}

	// Date is a bulk field; Track is not applied here (audio subdoc).
	set, unset = updateFromPatch(tagPatch{Date: strp("2021"), Track: strp("3")})
	if !reflect.DeepEqual(set, map[string]any{"date": "2021"}) {
		t.Errorf("date patch: want only date set, got %v", set)
	}
	if len(unset) != 0 {
		t.Errorf("date patch: want no unset, got %v", unset)
	}
}

func TestTextSummary(t *testing.T) {
	if s := textSummary(nil, false); s.Mixed || s.Common == nil || *s.Common != "" {
		t.Errorf("empty: want common='' not mixed, got %+v", s)
	}
	if s := textSummary([]string{"A"}, false); s.Mixed || s.Common == nil || *s.Common != "A" {
		t.Errorf("uniform: want common='A' not mixed, got %+v", s)
	}
	s := textSummary([]string{"B", "A"}, false)
	if !s.Mixed || s.Common != nil {
		t.Errorf("mixed: want mixed, no common, got %+v", s)
	}
	if !reflect.DeepEqual(s.Values, []string{"A", "B"}) {
		t.Errorf("mixed values should be sorted, got %v", s.Values)
	}

	// All files lack the field: uniform, common="".
	if s := textSummary(nil, true); s.Mixed || s.Common == nil || *s.Common != "" {
		t.Errorf("all-null: want common='' not mixed, got %+v", s)
	}
	// One file has a value, the rest lack the field entirely: this must
	// report mixed, not uniform — a bare distinct-value count of 1
	// otherwise hides that most files have no comment at all, and Save
	// would silently write that one file's value onto every other file.
	if s := textSummary([]string{"A"}, true); !s.Mixed || s.Common != nil {
		t.Errorf("one value + some null: want mixed, got %+v", s)
	}
	if s := textSummary([]string{"A"}, true); !reflect.DeepEqual(s.Values, []string{"", "A"}) {
		t.Errorf("one value + some null: want values=['','A'], got %v", s.Values)
	}
}

func TestSummarizeRating(t *testing.T) {
	if r := summarizeRating(nil, false); r.Mixed || r.Common != nil {
		t.Errorf("empty: got %+v", r)
	}
	if r := summarizeRating([]int{3}, false); r.Mixed || r.Common == nil || *r.Common != 3 {
		t.Errorf("uniform: got %+v", r)
	}
	if r := summarizeRating([]int{3, 4}, false); !r.Mixed || r.Common != nil {
		t.Errorf("mixed: got %+v", r)
	}
	// All files unrated: uniform, no common value.
	if r := summarizeRating(nil, true); r.Mixed || r.Common != nil {
		t.Errorf("all-unrated: got %+v", r)
	}
	// One file rated, the rest unrated: mixed, not "common=3".
	if r := summarizeRating([]int{3}, true); !r.Mixed || r.Common != nil {
		t.Errorf("one rating + some unrated: want mixed, got %+v", r)
	}
}

// TestBatchQueryCarriesEveryFilter is the guard on the widening bug. The
// selector used to be a hand-maintained struct naming a subset of the search
// params, and everything it failed to name was silently dropped — so "select
// all matching" applied to more files than the user had selected.
//
// The keys below are exactly the ones that were missing. They are asserted
// individually rather than through a round trip so that a future filter added
// to /api/search and forgotten here fails as a missing case, which is the
// mistake this replaces.
func TestBatchQueryCarriesEveryFilter(t *testing.T) {
	q, err := batchQuery{
		"library":      "lib",
		"q":            "text",
		"path":         "sub",
		"path_prefix":  "top/",
		"genre":        "Rock",
		"album":        "Live",
		"album_artist": "V/A",
		"artist":       "Someone",
		"comment":      "note",
		"keyword":      "beach",
		"min_rating":   "3",
		"missing":      "gps,rating",
		// Everything from here down was dropped before 2026-08-25.
		"kind":         "photo,video",
		"date_from":    "2024-01-01",
		"date_to":      "2024-12-31",
		"min_duration": "10",
		"max_duration": "60",
		"bbox":         "-1,-2,3,4",
	}.toQuery()
	if err != nil {
		t.Fatalf("toQuery: %v", err)
	}

	checks := []struct {
		field string
		got   any
		want  any
	}{
		{"Library", q.Library, "lib"},
		{"Text", q.Text, "text"},
		{"PathContains", q.PathContains, "sub"},
		{"PathPrefix", q.PathPrefix, "top/"},
		{"Genre", q.Genre, "Rock"},
		{"Album", q.Album, "Live"},
		{"AlbumArtist", q.AlbumArtist, "V/A"},
		{"ArtistContains", q.ArtistContains, "Someone"},
		{"CommentContains", q.CommentContains, "note"},
		{"Keyword", q.Keyword, "beach"},
		{"MinRating", q.MinRating, 3},
		{"DateFrom", q.DateFrom, "2024-01-01"},
		{"DateTo", q.DateTo, "2024-12-31"},
		{"MinDuration", q.MinDuration, 10.0},
		{"MaxDuration", q.MaxDuration, 60.0},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: got %v, want %v", c.field, c.got, c.want)
		}
	}
	if !reflect.DeepEqual(q.Missing, []string{"gps", "rating"}) {
		t.Errorf("Missing: got %v", q.Missing)
	}
	if !reflect.DeepEqual(q.Kinds, []string{"photo", "video"}) {
		t.Errorf("Kinds: got %v", q.Kinds)
	}
	if !reflect.DeepEqual(q.BBox, []float64{-1, -2, 3, 4}) {
		t.Errorf("BBox: got %v", q.BBox)
	}

	// An empty value is no filter at all, not a filter for the empty string —
	// the dashboard omits an unused control by sending "".
	if q, err := (batchQuery{"genre": ""}).toQuery(); err != nil || q.Genre != "" {
		t.Errorf("empty value: %v, %v", q.Genre, err)
	}

	// A number or boolean is accepted where the dashboard would send a
	// string, so a hand-written client is not rejected over JSON typing.
	var bq batchQuery
	if err := json.Unmarshal([]byte(`{"min_rating":4,"has_gps":true,"genre":null}`), &bq); err != nil {
		t.Fatalf("UnmarshalJSON: %v", err)
	}
	if bq["min_rating"] != "4" || bq["has_gps"] != "true" {
		t.Errorf("lenient decode: %v", bq)
	}
	if _, present := bq["genre"]; present {
		t.Errorf("a null filter should be absent, got %v", bq)
	}
}
