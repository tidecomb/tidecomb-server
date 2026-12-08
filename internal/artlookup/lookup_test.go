package artlookup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// itunesFake answers every iTunes request with results, recording
// "term|entity" (or "lookup:id") per request.
func itunesFake(results []itunesResult, queries *[]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path == "/lookup" {
			*queries = append(*queries, "lookup:"+q.Get("id"))
		} else {
			*queries = append(*queries, q.Get("term")+"|"+q.Get("entity"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	})
}

func TestITunesAlbum(t *testing.T) {
	var q []string
	c, _, _ := newTestClient(t, map[string]http.Handler{"itunes.apple.com": itunesFake([]itunesResult{
		{CollectionID: 1, CollectionName: "Other Album", ArtistName: "Band", ArtworkURL100: "https://is1.mzstatic.com/a/100x100bb.jpg"},
		{CollectionID: 2, CollectionName: "First Album", ArtistName: "Band", ArtworkURL100: "https://is1.mzstatic.com/b/100x100bb.jpg",
			PrimaryGenreName: "Alternative", ReleaseDate: "2014-05-12T07:00:00Z"},
		{CollectionID: 3, CollectionName: "No Art", ArtistName: "Band"},
	}, &q)})
	got, err := NewITunes(c).Album(context.Background(), "Band", "First Album")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("candidates = %d, want 2 (one has no artwork)", len(got))
	}
	b := got[0]
	if b.ID != "2" || b.Score != ScoreExact || b.Genre != "Alternative" || b.Year != "2014" || b.Kind != KindAlbum || b.WriteAlbum != "First Album" {
		t.Errorf("best = %+v", b)
	}
	if b.ImageURL != "https://is1.mzstatic.com/b/600x600bb.jpg" || b.ThumbURL != "https://is1.mzstatic.com/b/200x200bb.jpg" {
		t.Errorf("urls = %s %s", b.ImageURL, b.ThumbURL)
	}
	if q[0] != "Band First Album|album" {
		t.Errorf("query = %q", q[0])
	}
}

func TestITunesSong(t *testing.T) {
	var q []string
	c, _, _ := newTestClient(t, map[string]http.Handler{"itunes.apple.com": itunesFake([]itunesResult{
		{CollectionID: 1, CollectionName: "Hits", ArtistName: "Singer", CollectionArtistName: "Various Artists", TrackName: "Song", ArtworkURL100: "https://x.mzstatic.com/1/100x100bb.jpg"},
		{CollectionID: 2, CollectionName: "Song - Single", ArtistName: "Singer", TrackName: "Song", ArtworkURL100: "https://x.mzstatic.com/2/100x100bb.jpg", PrimaryGenreName: "Pop", ReleaseDate: "2013-01-01T08:00:00Z"},
	}, &q)})
	got, err := NewITunes(c).Song(context.Background(), "Singer", "Song")
	if err != nil {
		t.Fatal(err)
	}
	if got[0].ID != "2" || got[0].Score != ScoreSingle || got[1].Score != ScoreLoose || got[1].Kind != KindCompilation {
		t.Errorf("own release must rank above the compilation: %+v", got)
	}
	if got[0].WriteAlbum != "Song" || got[0].Genre != "Pop" || got[0].Year != "2013" || got[0].Title != "Song" {
		t.Errorf("fill values = %+v", got[0])
	}
	if q[0] != "Singer Song|song" {
		t.Errorf("query = %q", q[0])
	}
}

func TestITunesFallsBackToDiscography(t *testing.T) {
	var paths []string
	c, _, _ := newTestClient(t, map[string]http.Handler{"itunes.apple.com": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		paths = append(paths, r.URL.Path+"?"+q.Get("entity"))
		var res []map[string]any
		switch {
		case r.URL.Path == "/search" && q.Get("entity") == "album":
			res = []map[string]any{{"collectionId": 1, "collectionName": "Greatest Hits", "artistName": "Band", "artworkUrl100": "https://x.mzstatic.com/1/100x100bb.jpg"}}
		case r.URL.Path == "/search" && q.Get("entity") == "musicArtist":
			res = []map[string]any{{"artistId": 9, "artistName": "Band Tribute"}, {"artistId": 7, "artistName": "Band"}}
		case r.URL.Path == "/lookup" && q.Get("id") == "7":
			res = []map[string]any{
				{"wrapperType": "artist", "artistId": 7, "artistName": "Band"},
				{"wrapperType": "collection", "collectionId": 2, "collectionName": "Deep Cut", "artistName": "Band", "artworkUrl100": "https://x.mzstatic.com/2/100x100bb.jpg"},
			}
		default:
			t.Errorf("unexpected %s", r.URL)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": res})
	})})
	s := NewITunes(c)
	got, err := s.Album(context.Background(), "Band", "Deep Cut")
	if err != nil {
		t.Fatal(err)
	}
	if got[0].ID != "2" || got[0].Score != ScoreExact {
		t.Errorf("best = %+v", got[0])
	}
	// A second album by the same artist reuses the cached discography.
	_, _ = s.Album(context.Background(), "Band", "Other")
	if n := len(paths); n != 4 {
		t.Errorf("requests = %v, want the artist listed once", paths)
	}
}

func TestITunesSongPrefersStudioAlbum(t *testing.T) {
	var q []string
	c, _, _ := newTestClient(t, map[string]http.Handler{"itunes.apple.com": itunesFake([]itunesResult{
		{CollectionID: 1, CollectionName: "Song - Single", ArtistName: "Singer", TrackName: "Song", ArtworkURL100: "https://x.mzstatic.com/1/100x100bb.jpg"},
		{CollectionID: 2, CollectionName: "Record (Deluxe)", ArtistName: "Singer", TrackName: "Song", ArtworkURL100: "https://x.mzstatic.com/2/100x100bb.jpg"},
		{CollectionID: 3, CollectionName: "Record", ArtistName: "Singer", TrackName: "Song", ArtworkURL100: "https://x.mzstatic.com/3/100x100bb.jpg"},
		{CollectionID: 5, CollectionName: "RECORD", ArtistName: "Singer", TrackName: "Song", ArtworkURL100: "https://x.mzstatic.com/5/100x100bb.jpg"},
		{CollectionID: 6, CollectionName: "Record (Deluxe)", ArtistName: "Singer", TrackName: "Song", ArtworkURL100: "https://x.mzstatic.com/6/100x100bb.jpg"},
		{CollectionID: 4, CollectionName: "Now 99", ArtistName: "Singer", CollectionArtistName: "Various Artists", TrackName: "Song", ArtworkURL100: "https://x.mzstatic.com/4/100x100bb.jpg"},
	}, &q)})
	got, err := NewITunes(c).Song(context.Background(), "Singer", "Song")
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, x := range got {
		order = append(order, x.ID)
	}
	if strings.Join(order, ",") != "3,2,1,4" {
		t.Errorf("order = %v, want album, deluxe album, single, compilation, each listed once", order)
	}
	if got[0].WriteAlbum != "Record" || got[1].WriteAlbum != "Record" || got[2].WriteAlbum != "Song" {
		t.Errorf("write albums = %q %q %q", got[0].WriteAlbum, got[1].WriteAlbum, got[2].WriteAlbum)
	}
}

func TestITunesByID(t *testing.T) {
	var q []string
	c, n, _ := newTestClient(t, map[string]http.Handler{"itunes.apple.com": itunesFake([]itunesResult{
		{WrapperType: "collection", CollectionID: 42, CollectionName: "First Album (Deluxe)", ArtistName: "Band",
			ArtworkURL100: "https://x.mzstatic.com/42/100x100bb.jpg", PrimaryGenreName: "Rock", ReleaseDate: "2001-02-03T08:00:00Z"},
	}, &q)})
	s := NewITunes(c)
	got, err := s.ByID(context.Background(), "42")
	if err != nil || got == nil {
		t.Fatalf("ByID = %v, %v", got, err)
	}
	if !got.ByID || got.Score != ScoreExact || got.ID != "42" || got.Genre != "Rock" || got.Year != "2001" || got.WriteAlbum != "First Album" {
		t.Errorf("candidate = %+v", got)
	}
	if q[0] != "lookup:42" {
		t.Errorf("query = %v", q)
	}
	// An id the catalog no longer has does not resolve.
	if got, err := s.ByID(context.Background(), "43"); got != nil || err != nil {
		t.Errorf("unknown id = %+v, %v", got, err)
	}
	// Anything but digits is never sent.
	before := n.count()
	for _, id := range []string{"", "abc", "42&term=x", "1 2", strings.Repeat("9", 20)} {
		if got, err := s.ByID(context.Background(), id); got != nil || err != nil {
			t.Errorf("ByID(%q) = %+v, %v", id, got, err)
		}
	}
	if n.count() != before {
		t.Error("a malformed id was sent")
	}
}

const (
	rgRight = "11111111-2222-3333-4444-555555555555"
	rgNoArt = "22222222-2222-3333-4444-555555555555"
	rgWrong = "33333333-2222-3333-4444-555555555555"
)

// caaFake serves a front cover for rgRight only, recording each path.
func caaFake(hits *[]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits = append(*hits, r.URL.Path)
		if r.URL.Path != "/release-group/"+rgRight {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"images": []map[string]any{
			{"front": false, "thumbnails": map[string]string{"500": "http://coverartarchive.org/back-500.jpg"}},
			{"front": true, "image": "http://coverartarchive.org/orig.jpg", "thumbnails": map[string]string{
				"250": "http://coverartarchive.org/f-250.jpg", "500": "http://coverartarchive.org/f-500.jpg", "1200": "http://coverartarchive.org/f-1200.jpg"}},
		}})
	})
}

func TestMusicBrainzAlbum(t *testing.T) {
	var mbQuery string
	var caaHits []string
	c, _, _ := newTestClient(t, map[string]http.Handler{
		"musicbrainz.org": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mbQuery = r.URL.Query().Get("query")
			_ = json.NewEncoder(w).Encode(map[string]any{"release-groups": []map[string]any{
				{"id": rgWrong, "title": "Something Else", "artist-credit": []map[string]any{{"name": `Band "X"`}}},
				{"id": rgNoArt, "title": "First Album", "artist-credit": []map[string]any{{"name": `Band "X"`}}},
				{"id": rgRight, "title": "First Album", "primary-type": "Album", "first-release-date": "1999-10",
					"artist-credit": []map[string]any{{"name": `Band "X"`}}},
				{"id": "not-a-uuid", "title": "First Album", "artist-credit": []map[string]any{{"name": `Band "X"`}}},
			}})
		}),
		"coverartarchive.org": caaFake(&caaHits),
	})
	got, err := NewMusicBrainz(c).Album(context.Background(), `Band "X"`, "First Album")
	if err != nil {
		t.Fatal(err)
	}
	if mbQuery != `releasegroup:"First Album" AND artist:"Band \"X\""` {
		t.Errorf("query = %s", mbQuery)
	}
	if len(got) != 1 || got[0].ID != rgRight {
		t.Fatalf("candidates = %+v", got)
	}
	if got[0].ImageURL != "https://coverartarchive.org/f-500.jpg" || got[0].ThumbURL != "https://coverartarchive.org/f-250.jpg" {
		t.Errorf("urls = %s %s (front cover, https)", got[0].ImageURL, got[0].ThumbURL)
	}
	if got[0].Year != "1999" || got[0].Genre != "" || got[0].Kind != KindAlbum {
		t.Errorf("year/genre/kind = %+v (no genre from MusicBrainz in v1)", got[0])
	}
	if len(caaHits) != 2 {
		t.Errorf("CAA requests = %v; stop once an exact match is found, skip the poor match", caaHits)
	}
}

func TestMusicBrainzKinds(t *testing.T) {
	rg := func(primary string, secondary []string, artist string) mbReleaseGroup {
		r := mbReleaseGroup{PrimaryType: primary, SecondaryTypes: secondary}
		r.ArtistCredit = append(r.ArtistCredit, struct {
			Name       string `json:"name"`
			JoinPhrase string `json:"joinphrase"`
		}{Name: artist})
		return r
	}
	for want, r := range map[string]mbReleaseGroup{
		KindAlbum:       rg("Album", nil, "Band"),
		KindEP:          rg("EP", nil, "Band"),
		KindSingle:      rg("Single", nil, "Band"),
		KindCompilation: rg("Album", []string{"Compilation"}, "Band"),
	} {
		if got := r.kind(); got != want {
			t.Errorf("%+v: kind = %s, want %s", r, got, want)
		}
	}
	if got := rg("Album", nil, "Various Artists").kind(); got != KindCompilation {
		t.Errorf("various artists = %s", got)
	}
}

func TestMusicBrainzByID(t *testing.T) {
	var mbPaths, caaHits []string
	c, n, _ := newTestClient(t, map[string]http.Handler{
		"musicbrainz.org": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mbPaths = append(mbPaths, r.URL.Path+"?"+r.URL.RawQuery)
			id := strings.TrimPrefix(r.URL.Path, "/ws/2/release-group/")
			if id != rgRight && id != rgNoArt {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "title": "First Album", "primary-type": "EP",
				"first-release-date": "2005-06-07", "artist-credit": []map[string]any{{"name": "Band"}}})
		}),
		"coverartarchive.org": caaFake(&caaHits),
	})
	s := NewMusicBrainz(c)
	got, err := s.ByID(context.Background(), strings.ToUpper(rgRight))
	if err != nil || got == nil {
		t.Fatalf("ByID = %v, %v", got, err)
	}
	if !got.ByID || got.Score != ScoreExact || got.ID != rgRight || got.Year != "2005" || got.Kind != KindEP || got.ImageURL == "" {
		t.Errorf("candidate = %+v", got)
	}
	if mbPaths[0] != "/ws/2/release-group/"+rgRight+"?fmt=json&inc=artist-credits" {
		t.Errorf("request = %s", mbPaths[0])
	}
	// Gone from MusicBrainz, or no front cover: not resolved.
	for _, id := range []string{rgWrong, rgNoArt} {
		if got, err := s.ByID(context.Background(), id); got != nil || err != nil {
			t.Errorf("ByID(%s) = %+v, %v", id, got, err)
		}
	}
	before := n.count()
	for _, id := range []string{"", "x", "../../ws/2/artist", rgRight + "?inc=x"} {
		if got, err := s.ByID(context.Background(), id); got != nil || err != nil {
			t.Errorf("ByID(%q) = %+v, %v", id, got, err)
		}
	}
	if n.count() != before {
		t.Error("a malformed id was sent")
	}
}

// fake is a Source with canned answers, recording calls.
type fake struct {
	name  string
	album []Candidate
	song  []Candidate
	byID  map[string]*Candidate
	err   error
	calls []string
}

func (f *fake) Name() string { return f.name }
func (f *fake) Album(ctx context.Context, a, b string) ([]Candidate, error) {
	f.calls = append(f.calls, "album:"+a+"|"+b)
	return f.album, f.err
}
func (f *fake) Song(ctx context.Context, a, b string) ([]Candidate, error) {
	f.calls = append(f.calls, "song:"+a+"|"+b)
	return f.song, f.err
}
func (f *fake) ByID(ctx context.Context, id string) (*Candidate, error) {
	f.calls = append(f.calls, "id:"+id)
	return f.byID[id], f.err
}

func cand(source, id string, score float64) Candidate {
	return Candidate{Source: source, ID: id, Album: "Album " + id, Score: score, Kind: KindAlbum}
}

func TestGroupOrderAndAcceptance(t *testing.T) {
	ctx := context.Background()
	first := &fake{name: SourceITunes, album: []Candidate{cand(SourceITunes, "1", 1)}}
	second := &fake{name: SourceMusicBrainz, album: []Candidate{cand(SourceMusicBrainz, "m", 0.9)}}
	l := &Lookup{Sources: []Source{first, second}}

	r, err := l.Group(ctx, Query{Artist: "X", Album: "Y"})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.calls) != 0 || r.Pick(TierExact) == nil {
		t.Errorf("a confident first source must end the search: %+v", r)
	}

	first.album = []Candidate{cand(SourceITunes, "1", 0.5)}
	r, _ = l.Group(ctx, Query{Artist: "X", Album: "Y"})
	if len(second.calls) != 1 || r.Pick(TierExact) != nil || r.Best().Source != SourceMusicBrainz || len(r.Candidates) != 2 {
		t.Errorf("weak match: ask the next source, keep both, accept neither at exact: %+v", r)
	}
	if r.Pick(TierBest) == nil || r.Pick(TierAsk) != nil {
		t.Errorf("best tier applies 0.9; ask never applies")
	}

	first.album, first.err = nil, errors.New("boom")
	second.album = nil
	r, err = l.Group(ctx, Query{Artist: "X", Album: "Y"})
	if err != nil || len(r.Errors) != 1 || len(r.Candidates) != 0 {
		t.Errorf("a failed source is recorded, the next still asked: %+v %v", r, err)
	}

	first.err = &RateLimitError{Host: "itunes.apple.com"}
	if _, err := l.Group(ctx, Query{Artist: "X", Album: "Y"}); !errors.Is(err, ErrRateLimited) {
		t.Errorf("rate limit must stop the lookup: %v", err)
	}
	first.err = nil

	for _, q := range []Query{{Album: "Y"}, {Artist: "Unknown Artist", Album: "Y"}, {Artist: "X", Album: "Unknown Album"}} {
		first.calls, second.calls = nil, nil
		r, _ = l.Group(ctx, q)
		if !r.Skipped || len(first.calls)+len(second.calls) != 0 {
			t.Errorf("%+v: nothing to send, must be skipped without a request: %+v", q, r)
		}
	}
}

func TestGroupPlaceholderAlbumIsSingle(t *testing.T) {
	it := &fake{name: SourceITunes, song: []Candidate{cand(SourceITunes, "1", ScoreSingle)}}
	l := &Lookup{Sources: []Source{it}}
	r, err := l.Group(context.Background(), Query{Artist: "Singer", Album: "Unknown Album", Title: "Song"})
	if err != nil || len(it.calls) != 1 || it.calls[0] != "song:Singer|Song" || r.Pick(TierExact) == nil {
		t.Errorf("calls = %v, result = %+v, %v", it.calls, r, err)
	}
}

func TestGroupStoredIDFirst(t *testing.T) {
	ctx := context.Background()
	byID := cand(SourceMusicBrainz, rgRight, ScoreExact)
	byID.ByID = true
	it := &fake{name: SourceITunes, album: []Candidate{cand(SourceITunes, "1", 1)}}
	mb := &fake{name: SourceMusicBrainz, byID: map[string]*Candidate{rgRight: &byID}}
	l := &Lookup{Sources: []Source{it, mb}}

	r, err := l.Group(ctx, Query{Artist: "X", Album: "Y", MusicBrainzID: rgRight})
	if err != nil || len(r.Candidates) != 1 || !r.Candidates[0].ByID {
		t.Fatalf("result = %+v, %v", r, err)
	}
	if len(it.calls) != 0 || strings.Join(mb.calls, ",") != "id:"+rgRight {
		t.Errorf("a resolving id needs no text search: itunes %v, mb %v", it.calls, mb.calls)
	}

	// The id no longer resolves: fall back to text.
	it.calls, mb.calls = nil, nil
	r, err = l.Group(ctx, Query{Artist: "X", Album: "Y", MusicBrainzID: rgWrong, ITunesID: "77"})
	if err != nil || r.Best() == nil || r.Best().ID != "1" {
		t.Errorf("fallback result = %+v, %v", r, err)
	}
	if strings.Join(it.calls, ",") != "id:77,album:X|Y" {
		t.Errorf("itunes calls = %v", it.calls)
	}
}

func TestFileAsksAlbumAndSongMerged(t *testing.T) {
	ctx := context.Background()
	idCand := cand(SourceITunes, "9", ScoreExact)
	idCand.ByID = true
	it := &fake{
		name:  SourceITunes,
		album: []Candidate{cand(SourceITunes, "1", ScoreExact), cand(SourceITunes, "2", 0.6)},
		// The song is on the same release as album candidate 1 (scored lower
		// by the song search: kept once, at the higher score) and on another.
		song: []Candidate{cand(SourceITunes, "1", ScoreSingle), cand(SourceITunes, "3", ScoreLoose)},
		byID: map[string]*Candidate{"9": &idCand},
	}
	mb := &fake{name: SourceMusicBrainz}
	l := &Lookup{Sources: []Source{it, mb}}

	r, err := l.File(ctx, Query{Artist: "Singer", Album: "Real Album", Title: "Song", ITunesID: "9"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(it.calls, ",") != "id:9,album:Singer|Real Album,song:Singer|Song" {
		t.Errorf("itunes calls = %v (id, album and song, even with a resolving id)", it.calls)
	}
	var ids []string
	for _, c := range r.Candidates {
		ids = append(ids, c.ID)
	}
	if strings.Join(ids, ",") != "9,1,3,2" {
		t.Errorf("merged = %v, want id first among exact, release 1 once, then by score", ids)
	}
	if r.Candidates[1].Score != ScoreExact {
		t.Errorf("release 1 keeps its higher score: %+v", r.Candidates[1])
	}

	// A placeholder album is not searched as an album.
	it.calls = nil
	if _, err := l.File(ctx, Query{Artist: "Singer", Album: "Unknown Album", Title: "Song"}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(it.calls, ",") != "song:Singer|Song" {
		t.Errorf("placeholder album calls = %v", it.calls)
	}

	// Nothing to send at all.
	it.calls = nil
	if r, _ := l.File(ctx, Query{Title: "Song"}); !r.Skipped || len(it.calls) != 0 {
		t.Errorf("no artist and no id: %+v, calls %v", r, it.calls)
	}
}

// The ranking rules of TC-0228 Revision §2: score, then kind, then plain
// edition, then catalog order.
func TestRank(t *testing.T) {
	mk := func(source, id, album, kind string, score float64) Candidate {
		return Candidate{Source: source, ID: id, Album: album, Kind: kind, Score: score}
	}
	got := rank([]Candidate{
		mk(SourceITunes, "c", "Hits", KindCompilation, 0.95),
		mk(SourceITunes, "s", "Song - Single", KindSingle, 0.95),
		mk(SourceITunes, "d", "Record (Deluxe)", KindAlbum, 0.95),
		mk(SourceMusicBrainz, "m", "Other Record", KindAlbum, 0.95),
		mk(SourceITunes, "a", "Record", KindAlbum, 0.95),
		mk(SourceITunes, "x", "Exact", KindCompilation, 1),
		mk(SourceITunes, "a2", "record", KindAlbum, 0.95), // same release name and kind as "a"
	})
	var ids []string
	for _, c := range got {
		ids = append(ids, c.ID)
	}
	// m and a tie on everything: they keep the order they came in, which is
	// the order the sources were asked.
	if strings.Join(ids, ",") != "x,m,a,d,s,c" {
		t.Errorf("rank = %v", ids)
	}
}
