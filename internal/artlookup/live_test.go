//go:build live

package artlookup

import (
	"context"
	"testing"
)

// TestLive checks the real catalogs still answer in the shape this package
// parses. Run by hand, never in CI:
//
//	go test -tags live -run TestLive ./internal/artlookup
//
// It contacts itunes.apple.com, *.mzstatic.com, musicbrainz.org,
// coverartarchive.org and archive.org with one well-known public album and
// one of its songs, by text and then by the ids the text search returned,
// at the package's real rate limits (so it takes a while), and nothing else.
func TestLive(t *testing.T) {
	ctx := context.Background()
	c := New(Config{Version: "live-test"})
	const artist, album = "Pink Floyd", "The Dark Side of the Moon"
	ids := map[string]string{}
	for _, s := range []Source{NewITunes(c), NewMusicBrainz(c)} {
		got, err := s.Album(ctx, artist, album)
		if err != nil {
			t.Fatalf("%s: %v", s.Name(), err)
		}
		if len(got) == 0 || !TierExact.Accepts(got[0].Score) {
			t.Fatalf("%s: no confident match: %+v", s.Name(), got)
		}
		b := got[0]
		pic, err := c.Picture(ctx, b.ImageURL)
		if err != nil {
			t.Fatalf("%s: %s: %v", s.Name(), b.ImageURL, err)
		}
		t.Logf("%s text: %q by %q score %.2f kind %s genre %q year %q id %s; %s %dx%d %d bytes",
			s.Name(), b.Album, b.Artist, b.Score, b.Kind, b.Genre, b.Year, b.ID, pic.ContentType, pic.Width, pic.Height, len(pic.Data))
		if b.Year == "" {
			t.Errorf("%s: no year", s.Name())
		}
		ids[s.Name()] = b.ID

		byID, err := s.ByID(ctx, b.ID)
		if err != nil || byID == nil {
			t.Fatalf("%s by id %s: %+v, %v", s.Name(), b.ID, byID, err)
		}
		t.Logf("%s by id: %q year %q genre %q image %s", s.Name(), byID.Album, byID.Year, byID.Genre, byID.ImageURL)
	}

	songs, err := NewITunes(c).Song(ctx, artist, "Money")
	if err != nil || len(songs) == 0 {
		t.Fatalf("itunes song: %v %+v", err, songs)
	}
	t.Logf("itunes song: %q on %q (%s) score %.2f genre %q year %q", songs[0].Title, songs[0].Album, songs[0].Kind, songs[0].Score, songs[0].Genre, songs[0].Year)

	r, err := NewLookup(c).Group(ctx, Query{Artist: artist, Album: album, ITunesID: ids[SourceITunes], MusicBrainzID: ids[SourceMusicBrainz]})
	if err != nil || r.Pick(TierExact) == nil {
		t.Fatalf("group by stored ids: %+v, %v", r, err)
	}
	for _, c := range r.Candidates {
		if !c.ByID {
			t.Errorf("group with resolving ids searched text: %+v", c)
		}
	}
	t.Logf("group by ids: %d candidates, best %s %q", len(r.Candidates), r.Best().Source, r.Best().Album)
}
