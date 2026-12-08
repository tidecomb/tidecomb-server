package artlookup

import (
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// Scores fall into steps. Only the steps at or above ScoreEdition are exact
// in any sense; everything below is "similar" and scored continuously.
const (
	ScoreExact        = 1.0  // artist and album equal after Normalize; also a candidate resolved from a stored catalog id
	ScoreEdition      = 0.95 // equal once edition notes ("(Remastered)") are dropped
	ScoreSingle       = 0.95 // a track matched exactly by artist and title on the artist's own album, EP or single
	ScoreLoose        = 0.85 // an exact title found only on a compilation; the ceiling for anything only similar
	scoreTrackSimilar = 0.80 // the ceiling for a similar (not exact) track
)

var (
	fold      = transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)
	nonWord   = regexp.MustCompile(`[^\p{L}\p{N}]+`)
	bracketed = regexp.MustCompile(`\s*[\(\[\{][^\)\]\}]*[\)\]\}]\s*$`)
	dashed    = regexp.MustCompile(`(?i)\s+-\s+(.*\b(remaster(ed)?|deluxe|edition|expanded|anniversary|bonus|version|mono|stereo|reissue)\b.*)$`)
)

// Normalize lowercases, drops accents and punctuation, spells "&" as "and"
// and drops a leading "the", so "The Beatles" and "beatles" compare equal.
func Normalize(s string) string {
	s, _, _ = transform.String(fold, s)
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, "&", " and ")
	s = nonWord.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "the ")
	return s
}

// StripEdition removes trailing bracketed parts and dash-separated edition
// notes: "Album (Remastered 2009) [Deluxe]" becomes "Album".
func StripEdition(s string) string {
	for {
		t := bracketed.ReplaceAllString(s, "")
		t = dashed.ReplaceAllString(t, "")
		t = strings.TrimSpace(t)
		if t == "" {
			return s
		}
		if t == s {
			return t
		}
		s = t
	}
}

// placeholders are tag values written by taggers and media servers (Plex,
// iTunes, Windows) when the real value is missing. They name no album or
// artist, so grouping on them would give every such track one cover.
var placeholders = map[string]bool{
	"":               true,
	"unknown":        true,
	"unknown album":  true,
	"unknown artist": true,
	"no album":       true,
	"no artist":      true,
}

// IsPlaceholder reports whether an album or artist tag is empty or one of
// the stand-ins above ("Unknown Album", "[Unknown Artist]", ...).
// It does not drop a leading "the": "The Unknown" is a real name.
func IsPlaceholder(s string) bool {
	return placeholders[strings.TrimSpace(nonWord.ReplaceAllString(strings.ToLower(s), " "))]
}

// genrePlaceholders stand in for a missing genre: "Other" is ID3v1 genre 12,
// which taggers wrote when they had to write something.
var genrePlaceholders = map[string]bool{
	"":              true,
	"unknown":       true,
	"unknown genre": true,
	"other":         true,
	"genre":         true,
}

// IsPlaceholderGenre reports whether a genre tag is empty or a stand-in
// ("Unknown", "Other", "Genre"): a lookup may fill it without anyone ticking
// "replace" (TC-0228, Revision §3).
func IsPlaceholderGenre(s string) bool {
	return genrePlaceholders[strings.TrimSpace(nonWord.ReplaceAllString(strings.ToLower(s), " "))]
}

var (
	releaseSuffix = regexp.MustCompile(`(?i)\s+-\s+(single|ep)$`)
	noteDash      = regexp.MustCompile(`(?i)\s+-\s+[^-]*\b(remaster(ed)?|deluxe|edition|expanded|anniversary|bonus|version|mono|stereo|reissue|remix(es)?|mix|edit|extended|radio|feat\.?|featuring)\b[^-]*$`)
)

// CleanAlbum shortens a catalog's album name to what reads well on a small
// screen: Apple's " - Single" / " - EP" suffix and trailing notes in brackets
// or after a dash ("(Deluxe Edition)", "[Remastered]", "(feat. X)",
// " - Extended Remix") are dropped. A name that is all notes is kept as is.
// Only ever used for an album tag a lookup fills in; titles are never written.
func CleanAlbum(s string) string {
	s = strings.TrimSpace(s)
	orig := s
	for {
		t := releaseSuffix.ReplaceAllString(s, "")
		t = bracketed.ReplaceAllString(t, "")
		t = noteDash.ReplaceAllString(t, "")
		t = strings.TrimSpace(t)
		if t == "" {
			return orig
		}
		if t == s {
			return t
		}
		s = t
	}
}

// Release kinds, in the order a candidate is preferred among equal scores.
const (
	KindAlbum       = "album"
	KindEP          = "ep"
	KindSingle      = "single"
	KindCompilation = "compilation"
)

// ReleaseKind classifies a release from its name and artists.
// collectionArtist is the release's own artist, empty when it is the
// performer's.
func ReleaseKind(collection, collectionArtist, artist string) string {
	switch {
	case collectionArtist != "" && Normalize(collectionArtist) != Normalize(artist):
		return KindCompilation
	case IsVarious(artist):
		return KindCompilation
	case strings.HasSuffix(strings.ToLower(collection), " - single"):
		return KindSingle
	case strings.HasSuffix(strings.ToLower(collection), " - ep"):
		return KindEP
	}
	return KindAlbum
}

// KindRank orders kinds: the artist's studio album first.
func KindRank(kind string) int {
	switch kind {
	case KindEP:
		return 1
	case KindSingle:
		return 2
	case KindCompilation:
		return 3
	}
	return 0
}

// IsVarious reports whether an album artist names a compilation rather than
// a performer, in which case only the album title can be matched.
func IsVarious(artist string) bool {
	switch Normalize(artist) {
	case "various artists", "various", "va", "verschiedene interpreten", "artistes divers", "varios artistas":
		return true
	}
	return false
}

// ScoreAlbum scores a catalog album against the user's tags. wantArtist is
// the album artist (or the track artist when there is none).
func ScoreAlbum(wantArtist, wantAlbum, gotArtist, gotAlbum string) float64 {
	various := IsVarious(wantArtist)
	artistEq := various && (IsVarious(gotArtist) || gotArtist == "") || Normalize(wantArtist) == Normalize(gotArtist)
	if artistEq && Normalize(wantAlbum) == Normalize(gotAlbum) {
		return ScoreExact
	}
	if artistEq && Normalize(StripEdition(wantAlbum)) == Normalize(StripEdition(gotAlbum)) {
		return ScoreEdition
	}
	a := 1.0
	if !various {
		a = dice(Normalize(wantArtist), Normalize(gotArtist))
	}
	b := dice(Normalize(StripEdition(wantAlbum)), Normalize(StripEdition(gotAlbum)))
	return round(ScoreLoose * (a + b) / 2)
}

// ScoreTrack scores a catalog song against a track looked up by artist and
// title. ownRelease is false when the song came from a compilation, whose
// cover is less likely to be the one the user would pick.
func ScoreTrack(wantArtist, wantTitle, gotArtist, gotTitle string, ownRelease bool) float64 {
	if Normalize(wantArtist) == Normalize(gotArtist) &&
		Normalize(StripEdition(wantTitle)) == Normalize(StripEdition(gotTitle)) {
		if ownRelease {
			return ScoreSingle
		}
		return ScoreLoose
	}
	a := dice(Normalize(wantArtist), Normalize(gotArtist))
	b := dice(Normalize(StripEdition(wantTitle)), Normalize(StripEdition(gotTitle)))
	return round(scoreTrackSimilar * (a + b) / 2)
}

// dice is the Sørensen-Dice coefficient over word sets.
func dice(a, b string) float64 {
	wa, wb := uniq(strings.Fields(a)), uniq(strings.Fields(b))
	if len(wa) == 0 || len(wb) == 0 {
		return 0
	}
	common := 0
	for w := range wb {
		if wa[w] {
			common++
		}
	}
	return 2 * float64(common) / float64(len(wa)+len(wb))
}

func uniq(ws []string) map[string]bool {
	m := map[string]bool{}
	for _, w := range ws {
		m[w] = true
	}
	return m
}

func round(f float64) float64 { return float64(int(f*100+0.5)) / 100 }
