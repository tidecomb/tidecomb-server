package artlookup

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"sync"

	"github.com/tidecomb/tidecomb-server/internal/catalogid"
)

// ITunes searches Apple's public iTunes Search API (no key, no account).
type ITunes struct {
	c       *Client
	country string // storefront
	size    int    // pixels requested for the embedded picture

	mu     sync.Mutex
	albums map[string][]itunesResult // artist (normalized) -> discography, for this run
}

const itunesBase = "https://itunes.apple.com"

// NewITunes returns the iTunes source: the "us" storefront and 600 px covers
// (about 20 KB each, measured on the spike).
func NewITunes(c *Client) *ITunes {
	return &ITunes{c: c, country: "us", size: 600, albums: map[string][]itunesResult{}}
}

func (s *ITunes) Name() string { return SourceITunes }

type itunesResult struct {
	WrapperType          string `json:"wrapperType"`
	CollectionType       string `json:"collectionType"`
	CollectionID         int64  `json:"collectionId"`
	CollectionName       string `json:"collectionName"`
	ArtistID             int64  `json:"artistId"`
	ArtistName           string `json:"artistName"`
	CollectionArtistName string `json:"collectionArtistName"`
	TrackName            string `json:"trackName"`
	ArtworkURL100        string `json:"artworkUrl100"`
	PrimaryGenreName     string `json:"primaryGenreName"`
	ReleaseDate          string `json:"releaseDate"`
}

func (s *ITunes) search(ctx context.Context, term, entity string) ([]itunesResult, error) {
	limit := "10"
	if entity == "song" {
		limit = "25" // a song is on several releases; the album must be among them
	}
	q := url.Values{
		"term":    {term},
		"media":   {"music"},
		"entity":  {entity},
		"limit":   {limit},
		"country": {s.country},
	}
	return s.get(ctx, "/search?"+q.Encode())
}

func (s *ITunes) get(ctx context.Context, pathQuery string) ([]itunesResult, error) {
	var resp struct {
		Results []itunesResult `json:"results"`
	}
	if err := s.c.getJSON(ctx, itunesBase+pathQuery, &resp); err != nil {
		if err == errNotFound {
			return nil, nil
		}
		return nil, err
	}
	return resp.Results, nil
}

var artSize = regexp.MustCompile(`/\d+x\d+(bb)?(-\d+)?\.(jpg|png|webp)$`)

// sized rewrites an artworkUrl100 to the requested square size, JPEG. The
// URL pattern is Apple's, unofficial but long stable; a URL that does not
// fit it is used as it is.
func sized(u string, px int) string {
	if !artSize.MatchString(u) {
		return u
	}
	return artSize.ReplaceAllString(u, fmt.Sprintf("/%dx%dbb.jpg", px, px))
}

// discography lists an artist's albums: find the artist whose name matches
// exactly, then look up its albums. Measured 2026-12-06: the plain search for
// "artist album" can rank ten other albums by the same artist above the one
// asked for, while the artist's album list holds it. Cached per artist for
// the run, since a library holds many albums by one artist.
func (s *ITunes) discography(ctx context.Context, artist string) ([]itunesResult, error) {
	key := Normalize(artist)
	s.mu.Lock()
	cached, ok := s.albums[key]
	s.mu.Unlock()
	if ok {
		return cached, nil
	}
	artists, err := s.search(ctx, artist, "musicArtist")
	if err != nil {
		return nil, err
	}
	var albums []itunesResult
	for _, a := range artists {
		if a.ArtistID == 0 || Normalize(a.ArtistName) != key {
			continue
		}
		q := url.Values{"id": {strconv.FormatInt(a.ArtistID, 10)}, "entity": {"album"}, "limit": {"200"}, "country": {s.country}}
		res, err := s.get(ctx, "/lookup?"+q.Encode())
		if err != nil {
			return nil, err
		}
		for _, r := range res {
			if r.WrapperType == "collection" {
				albums = append(albums, r)
			}
		}
		break
	}
	s.mu.Lock()
	s.albums[key] = albums
	s.mu.Unlock()
	return albums, nil
}

// Album searches albums by artist + album (album alone for a compilation),
// falling back to the artist's discography when the search has no exact
// match.
func (s *ITunes) Album(ctx context.Context, artist, album string) ([]Candidate, error) {
	various := IsVarious(artist)
	term := artist + " " + album
	if various {
		term = album
	}
	res, err := s.search(ctx, term, "album")
	if err != nil {
		return nil, err
	}
	out := s.albumCandidates(artist, album, res)
	if !various && (len(out) == 0 || out[0].Score < ScoreEdition) {
		more, err := s.discography(ctx, artist)
		if err != nil {
			return out, err
		}
		out = append(out, s.albumCandidates(artist, album, more)...)
	}
	return best(rank(out)), nil
}

func (s *ITunes) candidate(r itunesResult) Candidate {
	return Candidate{
		Source:     SourceITunes,
		Artist:     r.ArtistName,
		Album:      r.CollectionName,
		ThumbURL:   sized(r.ArtworkURL100, 200),
		ImageURL:   sized(r.ArtworkURL100, s.size),
		ID:         strconv.FormatInt(r.CollectionID, 10),
		Kind:       ReleaseKind(r.CollectionName, r.CollectionArtistName, r.ArtistName),
		WriteAlbum: CleanAlbum(r.CollectionName),
		Genre:      r.PrimaryGenreName,
		Year:       year(r.ReleaseDate),
	}
}

func (s *ITunes) albumCandidates(artist, album string, res []itunesResult) []Candidate {
	var out []Candidate
	for _, r := range res {
		if r.ArtworkURL100 == "" || r.CollectionName == "" || r.CollectionID == 0 {
			continue
		}
		c := s.candidate(r)
		c.Score = ScoreAlbum(artist, album, r.ArtistName, r.CollectionName)
		out = append(out, c)
	}
	return out
}

// Song searches songs by artist + title. A song's own album, EP or single
// scores above a compilation it also appears on.
func (s *ITunes) Song(ctx context.Context, artist, title string) ([]Candidate, error) {
	res, err := s.search(ctx, artist+" "+title, "song")
	if err != nil {
		return nil, err
	}
	var out []Candidate
	for _, r := range res {
		if r.ArtworkURL100 == "" || r.CollectionName == "" || r.CollectionID == 0 {
			continue
		}
		c := s.candidate(r)
		c.Title = r.TrackName
		// A compilation shows a different artist (often "Various Artists")
		// as the collection's artist.
		c.Score = ScoreTrack(artist, title, r.ArtistName, r.TrackName, c.Kind != KindCompilation)
		out = append(out, c)
	}
	return best(rank(out)), nil
}

// ByID looks a collection id up (/lookup?id=): artwork, genre and date in
// one answer. Anything but digits is not sent.
func (s *ITunes) ByID(ctx context.Context, id string) (*Candidate, error) {
	if !catalogid.ValidITunes(id) {
		return nil, nil
	}
	q := url.Values{"id": {id}, "country": {s.country}}
	res, err := s.get(ctx, "/lookup?"+q.Encode())
	if err != nil {
		return nil, err
	}
	for _, r := range res {
		if r.WrapperType != "collection" || strconv.FormatInt(r.CollectionID, 10) != id || r.ArtworkURL100 == "" {
			continue
		}
		c := s.candidate(r)
		c.Score, c.ByID = ScoreExact, true
		return &c, nil
	}
	return nil, nil
}
