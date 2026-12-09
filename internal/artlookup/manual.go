package artlookup

import (
	"context"
	"fmt"
	"strings"
)

// HasSongSearch reports whether a source can search by song title:
// MusicBrainz is used for albums only (see MusicBrainz.Song).
func HasSongSearch(source string) bool { return source == SourceITunes }

// Manual asks one catalog about text a user typed in place of the file's
// tags: by album when album is set, else by song title. Candidates are scored
// against that text. Unlike Group and File it asks exactly the source named,
// however confident another one would have been.
func (l *Lookup) Manual(ctx context.Context, source, artist, album, title string) (Result, error) {
	for _, s := range l.Sources {
		if s.Name() != source {
			continue
		}
		var c []Candidate
		var err error
		if a := strings.TrimSpace(album); a != "" {
			c, err = s.Album(ctx, strings.TrimSpace(artist), a)
		} else {
			c, err = s.Song(ctx, strings.TrimSpace(artist), strings.TrimSpace(title))
		}
		if stopErr(ctx, err) {
			return Result{}, err
		}
		res := Result{Candidates: rank(c)}
		if err != nil {
			res.Errors = []string{s.Name() + ": " + err.Error()}
		}
		return res, nil
	}
	return Result{}, fmt.Errorf("artlookup: no source %q", source)
}
