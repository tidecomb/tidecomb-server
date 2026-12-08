package artlookup

import (
	"context"
	"net/url"
	"regexp"
	"strings"
)

// MusicBrainz searches MusicBrainz release groups and takes their front cover
// from the Cover Art Archive (which serves the images from archive.org). Both
// are free and keyless; MusicBrainz allows one request a second per client and
// asks for a User-Agent naming the application, which UserAgent does.
type MusicBrainz struct {
	c    *Client
	size int // 1200 or more picks the 1200 px thumbnail, else 500
}

const (
	mbBase  = "https://musicbrainz.org"
	caaBase = "https://coverartarchive.org"
)

// NewMusicBrainz returns the MusicBrainz + Cover Art Archive source, 500 px
// covers.
func NewMusicBrainz(c *Client) *MusicBrainz { return &MusicBrainz{c: c, size: 600} }

func (s *MusicBrainz) Name() string { return SourceMusicBrainz }

// quote makes a Lucene phrase from user text.
func quote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + r.Replace(s) + `"`
}

type mbReleaseGroup struct {
	ID               string   `json:"id"`
	Title            string   `json:"title"`
	PrimaryType      string   `json:"primary-type"`
	SecondaryTypes   []string `json:"secondary-types"`
	FirstReleaseDate string   `json:"first-release-date"`
	ArtistCredit     []struct {
		Name       string `json:"name"`
		JoinPhrase string `json:"joinphrase"`
	} `json:"artist-credit"`
}

func (r mbReleaseGroup) artist() string {
	var b strings.Builder
	for _, c := range r.ArtistCredit {
		b.WriteString(c.Name)
		b.WriteString(c.JoinPhrase)
	}
	return b.String()
}

func (r mbReleaseGroup) kind() string {
	for _, t := range r.SecondaryTypes {
		if strings.EqualFold(t, "Compilation") {
			return KindCompilation
		}
	}
	if IsVarious(r.artist()) {
		return KindCompilation
	}
	switch strings.ToLower(r.PrimaryType) {
	case "ep":
		return KindEP
	case "single":
		return KindSingle
	}
	return KindAlbum
}

func (r mbReleaseGroup) candidate() Candidate {
	return Candidate{
		Source:     SourceMusicBrainz,
		Artist:     r.artist(),
		Album:      r.Title,
		ID:         r.ID,
		Kind:       r.kind(),
		WriteAlbum: CleanAlbum(r.Title),
		Year:       year(r.FirstReleaseDate),
		// Genre stays empty: MusicBrainz has genres only behind an extra,
		// community-voted request (TC-0228 Q5, not in v1).
	}
}

type caaImage struct {
	Front      bool              `json:"front"`
	Image      string            `json:"image"`
	Thumbnails map[string]string `json:"thumbnails"`
}

// Album searches release groups by album and artist (album alone for a
// compilation) and asks the Cover Art Archive about the most plausible few.
func (s *MusicBrainz) Album(ctx context.Context, artist, album string) ([]Candidate, error) {
	query := "releasegroup:" + quote(album)
	if !IsVarious(artist) {
		query += " AND artist:" + quote(artist)
	}
	q := url.Values{"query": {query}, "fmt": {"json"}, "limit": {"8"}}
	var resp struct {
		ReleaseGroups []mbReleaseGroup `json:"release-groups"`
	}
	if err := s.c.getJSON(ctx, mbBase+"/ws/2/release-group/?"+q.Encode(), &resp); err != nil {
		if err == errNotFound {
			return nil, nil
		}
		return nil, err
	}
	var scored []Candidate
	for _, rg := range resp.ReleaseGroups {
		if !mbid.MatchString(rg.ID) {
			continue
		}
		c := rg.candidate()
		c.Score = ScoreAlbum(artist, album, c.Artist, c.Album)
		scored = append(scored, c)
	}
	scored = best(scored)
	// Ask the Cover Art Archive only about the most plausible few, and stop
	// at the first exact match that has a front cover.
	var out []Candidate
	for i, c := range scored {
		if i >= 3 || c.Score < BestFloor {
			break
		}
		ok, err := s.withFront(ctx, &c)
		if err != nil {
			return out, err
		}
		if !ok {
			continue
		}
		out = append(out, c)
		if c.Score >= ScoreExact {
			break
		}
	}
	return out, nil
}

// Song is not offered: matching a lone recording to the right release is
// far weaker than iTunes' song search, so MusicBrainz is used for albums only.
func (s *MusicBrainz) Song(ctx context.Context, artist, title string) ([]Candidate, error) {
	return nil, nil
}

var mbid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ByID looks a release-group id up: its title, artist, type and date from
// MusicBrainz, then its front cover from the Cover Art Archive. Anything
// but a lowercase UUID is not sent. An id with no front cover does not
// resolve (there is nothing to apply), so the lookup falls back to text.
func (s *MusicBrainz) ByID(ctx context.Context, id string) (*Candidate, error) {
	id = strings.ToLower(id)
	if !mbid.MatchString(id) {
		return nil, nil
	}
	var rg mbReleaseGroup
	q := url.Values{"fmt": {"json"}, "inc": {"artist-credits"}}
	if err := s.c.getJSON(ctx, mbBase+"/ws/2/release-group/"+id+"?"+q.Encode(), &rg); err != nil {
		if err == errNotFound {
			return nil, nil
		}
		return nil, err
	}
	if rg.ID != id {
		return nil, nil
	}
	c := rg.candidate()
	c.Score, c.ByID = ScoreExact, true
	ok, err := s.withFront(ctx, &c)
	if err != nil || !ok {
		return nil, err
	}
	return &c, nil
}

// withFront fills the candidate's picture URLs from the Cover Art Archive;
// ok is false when the release group has no usable front cover.
func (s *MusicBrainz) withFront(ctx context.Context, c *Candidate) (bool, error) {
	front, err := s.front(ctx, c.ID)
	if err != nil || front == nil {
		return false, err
	}
	c.ThumbURL = https(pick(front, "250", "small"))
	if s.size >= 1200 {
		c.ImageURL = https(pick(front, "1200", "large", "500"))
	} else {
		c.ImageURL = https(pick(front, "500", "large"))
	}
	return c.ImageURL != "", nil
}

func (s *MusicBrainz) front(ctx context.Context, id string) (*caaImage, error) {
	var resp struct {
		Images []caaImage `json:"images"`
	}
	err := s.c.getJSON(ctx, caaBase+"/release-group/"+url.PathEscape(id), &resp)
	if err == errNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for i := range resp.Images {
		if resp.Images[i].Front {
			return &resp.Images[i], nil
		}
	}
	return nil, nil
}

func pick(img *caaImage, keys ...string) string {
	for _, k := range keys {
		if u := img.Thumbnails[k]; u != "" {
			return u
		}
	}
	return ""
}

// https upgrades the Cover Art Archive's http links; any other http URL is
// left alone and then refused by the allow-list when fetched.
func https(u string) string {
	if strings.HasPrefix(u, "http://") && (strings.Contains(u, "archive.org/") || strings.Contains(u, "coverartarchive.org/")) {
		return "https://" + strings.TrimPrefix(u, "http://")
	}
	return u
}
