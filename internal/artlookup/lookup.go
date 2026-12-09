package artlookup

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
)

// Sources, as Candidate.Source names them.
const (
	SourceITunes      = "itunes"
	SourceMusicBrainz = "musicbrainz"
)

// Candidate is one release a lookup offers.
type Candidate struct {
	Source   string  `json:"source"` // SourceITunes or SourceMusicBrainz
	Artist   string  `json:"artist"`
	Album    string  `json:"album"`           // the catalog's own name for the release
	Title    string  `json:"title,omitempty"` // a song search's matching track
	Score    float64 `json:"score"`
	ThumbURL string  `json:"thumb_url"`
	ImageURL string  `json:"image_url"`
	// ID is the release's catalog id: an iTunes collection id or a
	// MusicBrainz release-group id. Stored in the file, it makes the next
	// lookup exact.
	ID string `json:"id"`
	// ByID is true when the candidate came from a stored id rather than a
	// text search; its score is ScoreExact.
	ByID bool   `json:"by_id,omitempty"`
	Kind string `json:"kind"` // KindAlbum, KindEP, KindSingle or KindCompilation

	// What applying this candidate would fill, where the file's value is
	// missing: the album shortened by CleanAlbum, the genre (iTunes only;
	// empty from MusicBrainz) and the release year (empty when unknown).
	WriteAlbum string `json:"write_album"`
	Genre      string `json:"genre,omitempty"`
	Year       string `json:"year,omitempty"`
	// byTitle: found by song title in an album group's lookup.
	byTitle bool
}

// Query is what is known about the file or group being looked up. Only these
// fields can ever reach a catalog, and only the ones the lookup needs.
type Query struct {
	// Artist is the album artist, else the track artist, for an album
	// group; the track artist for a single.
	Artist string
	Album  string
	Title  string
	// Stored catalog ids, when the file carries them.
	ITunesID      string
	MusicBrainzID string
}

// Single reports whether the query is looked up as a single (artist +
// title): its album is empty or a placeholder such as "Unknown Album".
func (q Query) Single() bool { return IsPlaceholder(q.Album) }

func (q Query) artist() string {
	if IsPlaceholder(q.Artist) {
		return ""
	}
	return strings.TrimSpace(q.Artist)
}

// Source is one catalog.
type Source interface {
	Name() string
	// Album returns candidates for an album, best first, scored.
	Album(ctx context.Context, artist, album string) ([]Candidate, error)
	// Song returns candidates for a track looked up by artist and title; a
	// source that cannot search songs returns nil, nil.
	Song(ctx context.Context, artist, title string) ([]Candidate, error)
	// ByID resolves a stored catalog id of this source. It returns nil, nil
	// when the id no longer resolves (or is not this source's id format),
	// which is when a lookup falls back to text.
	ByID(ctx context.Context, id string) (*Candidate, error)
}

// Lookup is one run's: its sources keep per-run caches (an iTunes artist's
// discography), so make a new one per run, on the shared Client.
type Lookup struct {
	Sources []Source
}

// NewLookup returns iTunes first, then MusicBrainz with the Cover Art
// Archive.
func NewLookup(c *Client) *Lookup {
	return &Lookup{Sources: []Source{NewITunes(c), NewMusicBrainz(c)}}
}

// Result is a lookup's outcome.
type Result struct {
	// Candidates, best first (see rank), at most maxCandidates.
	Candidates []Candidate `json:"candidates"`
	// Skipped: there was nothing to send (no artist, or a single with no
	// title). Nothing was asked.
	Skipped bool `json:"skipped,omitempty"`
	// Errors from sources that failed other than by rate limit or
	// cancellation; the other sources were still asked.
	Errors []string `json:"errors,omitempty"`
}

// Best is the top candidate, or nil.
func (r Result) Best() *Candidate {
	if len(r.Candidates) == 0 {
		return nil
	}
	return &r.Candidates[0]
}

// Pick is the candidate the tier applies without asking, or nil. One that
// Group found by song title for an album it could not match is never it.
func (r Result) Pick(t Tier) *Candidate {
	if b := r.Best(); b != nil && !b.byTitle && t.Accepts(b.Score) {
		return b
	}
	return nil
}

const maxCandidates = 8

// stopErr reports errors that end a lookup instead of being recorded
// against one source: the run is cancelled, or a catalog keeps refusing.
// A source's own timeout is not one: it is recorded and the next source is
// asked.
func stopErr(ctx context.Context, err error) bool {
	return err != nil && (ctx.Err() != nil || errors.Is(err, ErrRateLimited))
}

// Group looks up an album group or a single for a bulk run. Stored ids come
// first; only when none resolves does it search by text: an album group by
// artist + album, each source in turn until one has a confident match (at
// least ScoreEdition: iTunes first, MusicBrainz only when iTunes has none);
// a single (placeholder album) by artist + title. An album group with no
// confident match is searched by title too, since the album tag may be what
// is wrong; what that finds waits for a choice (see Pick).
func (l *Lookup) Group(ctx context.Context, q Query) (Result, error) {
	var res Result
	if err := l.byID(ctx, q, &res); err != nil {
		return Result{}, err
	}
	if len(res.Candidates) > 0 {
		res.Candidates = rank(res.Candidates)
		return res, nil
	}
	if q.artist() == "" || (q.Single() && strings.TrimSpace(q.Title) == "") {
		return Result{Skipped: true}, nil
	}
	var err error
	if q.Single() {
		err = l.songs(ctx, q, &res)
	} else {
		err = l.albums(ctx, q, &res)
		confident := slices.ContainsFunc(res.Candidates, func(c Candidate) bool { return c.Score >= ScoreEdition })
		if err == nil && !confident && strings.TrimSpace(q.Title) != "" {
			n := len(res.Candidates)
			err = l.songs(ctx, q, &res)
			for i := n; i < len(res.Candidates); i++ {
				res.Candidates[i].byTitle = true
			}
		}
	}
	if err != nil {
		return Result{}, err
	}
	res.Candidates = rank(res.Candidates)
	return res, nil
}

// File looks up one file for the single-file dialog. It asks everything one
// file can usefully ask: its stored ids, then (stored ids never hide a
// better candidate) the album search when the album is real, and the song
// search, merged and ranked. The album tag may be the thing that is wrong,
// which is why the song search is asked too.
func (l *Lookup) File(ctx context.Context, q Query) (Result, error) {
	hasID := q.ITunesID != "" || q.MusicBrainzID != ""
	if !hasID && (q.artist() == "" || (q.Single() && strings.TrimSpace(q.Title) == "")) {
		return Result{Skipped: true}, nil
	}
	var res Result
	if err := l.byID(ctx, q, &res); err != nil {
		return Result{}, err
	}
	if q.artist() != "" {
		if !q.Single() {
			if err := l.albums(ctx, q, &res); err != nil {
				return Result{}, err
			}
		}
		if strings.TrimSpace(q.Title) != "" {
			if err := l.songs(ctx, q, &res); err != nil {
				return Result{}, err
			}
		}
	}
	res.Candidates = rank(res.Candidates)
	return res, nil
}

func (q Query) id(source string) string {
	switch source {
	case SourceITunes:
		return strings.TrimSpace(q.ITunesID)
	case SourceMusicBrainz:
		return strings.TrimSpace(q.MusicBrainzID)
	}
	return ""
}

func (l *Lookup) byID(ctx context.Context, q Query, res *Result) error {
	for _, s := range l.Sources {
		id := q.id(s.Name())
		if id == "" {
			continue
		}
		c, err := s.ByID(ctx, id)
		if stopErr(ctx, err) {
			return err
		}
		if err != nil {
			res.Errors = append(res.Errors, s.Name()+": "+err.Error())
			continue
		}
		if c != nil {
			res.Candidates = append(res.Candidates, *c)
		}
	}
	return nil
}

func (l *Lookup) albums(ctx context.Context, q Query, res *Result) error {
	for _, s := range l.Sources {
		c, err := s.Album(ctx, q.artist(), strings.TrimSpace(q.Album))
		if stopErr(ctx, err) {
			return err
		}
		if err != nil {
			res.Errors = append(res.Errors, s.Name()+": "+err.Error())
		}
		res.Candidates = append(res.Candidates, c...)
		if len(c) > 0 && c[0].Score >= ScoreEdition {
			return nil
		}
	}
	return nil
}

func (l *Lookup) songs(ctx context.Context, q Query, res *Result) error {
	for _, s := range l.Sources {
		c, err := s.Song(ctx, q.artist(), strings.TrimSpace(q.Title))
		if stopErr(ctx, err) {
			return err
		}
		if err != nil {
			res.Errors = append(res.Errors, s.Name()+": "+err.Error())
		}
		res.Candidates = append(res.Candidates, c...)
		if len(c) > 0 && c[0].Score >= ScoreSingle {
			return nil
		}
	}
	return nil
}

// rank merges candidates from every search: one per release (source + id,
// keeping the higher score), one per release name and kind (the catalog
// lists one album several times: clean and explicit, regional reissues; the
// deluxe edition stays a separate choice), sorted, at most maxCandidates.
func rank(c []Candidate) []Candidate {
	sortCandidates(c)
	seenID := map[string]bool{}
	seenName := map[string]bool{}
	var out []Candidate
	for _, x := range c {
		idKey := x.Source + "\x1f" + x.ID
		nameKey := x.Kind + "\x1f" + Normalize(x.Album)
		if (x.ID != "" && seenID[idKey]) || seenName[nameKey] {
			continue
		}
		seenID[idKey], seenName[nameKey] = true, true
		out = append(out, x)
		if len(out) == maxCandidates {
			break
		}
	}
	return out
}

// sortCandidates orders by score; among equal scores, the artist's studio
// album before an EP, a single or a compilation, then a plain edition before
// one carrying notes ("(Deluxe)"), then catalog order (the order the
// sources were asked: iTunes before MusicBrainz).
func sortCandidates(c []Candidate) {
	sort.SliceStable(c, func(i, j int) bool {
		if c[i].Score != c[j].Score {
			return c[i].Score > c[j].Score
		}
		if ri, rj := KindRank(c[i].Kind), KindRank(c[j].Kind); ri != rj {
			return ri < rj
		}
		return plain(c[i]) && !plain(c[j])
	})
}

func plain(c Candidate) bool { return CleanAlbum(c.Album) == c.Album }

// best sorts one source's candidates and keeps the top five.
func best(c []Candidate) []Candidate {
	sortCandidates(c)
	if len(c) > 5 {
		c = c[:5]
	}
	return c
}

// getJSON fetches url into v.
func (c *Client) getJSON(ctx context.Context, url string, v any) error {
	data, err := c.get(ctx, url, "application/json", 8<<20)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// year takes the year from a catalog date ("2014-05-12T07:00:00Z",
// "2014-05", "2014"); empty when there is none.
func year(date string) string {
	if len(date) < 4 {
		return ""
	}
	for _, r := range date[:4] {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return date[:4]
}
