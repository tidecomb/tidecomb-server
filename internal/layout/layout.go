// Package layout renders a library's destination-path template from a
// file's metadata. It is pure (no DB or filesystem access) so it can be
// unit-tested directly and reused by both config validation and the
// future add/upload API, which will place a file at
// filepath.Join(lib.Path, Render(lib.Structure, fields)).
package layout

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Fields carries the metadata values available to a structure template.
// They mirror the descriptive fields the scanner extracts
// (internal/scan/metadata.go), plus Ext for the file's extension.
type Fields struct {
	Title         string
	Artist        string
	Album         string
	AlbumArtist   string
	Genre         string
	Comment       string
	Date          string
	CatalogNumber string
	Rating        int    // 0..5, <0 = unrated
	Track         int    // 0 = none
	Base          string // current filename without its extension
	Ext           string // leading dot, e.g. ".mp4"
}

// tokenRe matches a {token} placeholder with optional conditional
// affixes: double-quoted literals may sit immediately before and/or after
// the (unquoted) token name inside the braces — {"prefix"token"suffix"} —
// mirroring kid3's format-code syntax. Submatches: 1=prefix, 2=token,
// 3=suffix. A plain {token} matches with empty affixes.
var tokenRe = regexp.MustCompile(`\{(?:"([^"]*)")?([a-z_]+)(?:"([^"]*)")?\}`)

// braceRe matches any {...} group so Validate can reject a brace group
// that is not a well-formed format code.
var braceRe = regexp.MustCompile(`\{[^{}]*\}`)

// allowed is the set of recognized template tokens.
var allowed = map[string]bool{
	"title": true, "artist": true, "album": true, "album_artist": true,
	"genre": true, "comment": true, "date": true, "year": true,
	"month": true, "catalog_number": true, "rating": true, "track": true,
	"filename": true,
}

// Validate reports whether a structure template is non-empty, contains
// only well-formed format codes, and uses only known tokens. Config load
// calls this so typos fail fast. Each {...} group must be a complete
// format code (optionally with quoted affixes); a stray/malformed brace
// group like {"x} or {bad token} is rejected.
func Validate(template string) error {
	if strings.TrimSpace(template) == "" {
		return errors.New("structure template is empty")
	}
	for _, g := range braceRe.FindAllString(template, -1) {
		m := tokenRe.FindStringSubmatch(g)
		if m == nil || m[0] != g {
			return fmt.Errorf("invalid format code %q", g)
		}
		if !allowed[m[2]] {
			return fmt.Errorf("unknown structure token %q (allowed: %s)", m[2], allowedList())
		}
	}
	return nil
}

// Render renders template into a relative, slash-separated destination
// path (with Ext appended). Token values are scrubbed to a conservative,
// cross-platform-safe character set and each path segment is finalized so
// the result can never contain an empty, "."/".." , or traversing segment.
//
// A plain {token} with no value falls back to a per-token "Unknown X"
// label (track/rating render 0 when unset). A conditional format code
// carrying a quoted affix — {"prefix"token"suffix"} — instead collapses
// to "" when its token is empty, so e.g. {track" - "} drops both the
// number and its separator for an untracked file. A segment that collapses
// away entirely — {month"/"} on a file with no month — is dropped rather
// than becoming an "Unknown" directory, so an optional level truncates.
func Render(template string, f Fields) (string, error) {
	if err := Validate(template); err != nil {
		return "", err
	}
	if err := checkExt(f.Ext); err != nil {
		return "", err
	}
	rendered := tokenRe.ReplaceAllStringFunc(template, func(m string) string {
		sub := tokenRe.FindStringSubmatch(m)
		prefix, token, suffix := sub[1], sub[2], sub[3]
		if prefix != "" || suffix != "" { // conditional format code
			if f.tokenEmpty(token) {
				return ""
			}
			return prefix + scrub(f.value(token)) + suffix
		}
		if v := scrub(f.value(token)); v != "" {
			return v
		}
		return fallbackLabel(token)
	})
	rendered = strings.Trim(rendered, "/")
	parts := make([]string, 0, strings.Count(rendered, "/")+1)
	for _, p := range strings.Split(rendered, "/") {
		if p == "" {
			// A wholly-collapsed conditional segment: drop the level.
			// (A segment that had content but sanitizes to nothing still
			// falls through to finalizeSegment's "Unknown" guard.)
			continue
		}
		parts = append(parts, finalizeSegment(p))
	}
	if len(parts) == 0 {
		parts = append(parts, "Unknown")
	}
	return strings.Join(parts, "/") + f.Ext, nil
}

// Name renders just the file's name — Base scrubbed and finalized, with Ext
// appended — for a caller that has already chosen the directory and so has
// no template to render.
//
// It exists so that a destination which is *not* template-derived (the
// library inbox, or a directory the user picked in the dashboard) still puts
// the client-declared filename through exactly the same guard a {filename}
// segment gets: scrub's allow-list, finalizeSegment's dot-trimming and
// length cap, and checkExt on the one part that is appended raw. A second,
// weaker sanitiser at each such call site is how the two drift apart.
func Name(f Fields) (string, error) {
	if err := checkExt(f.Ext); err != nil {
		return "", err
	}
	base := scrub(f.Base)
	if base == "" {
		base = fallbackLabel("filename")
	}
	return finalizeSegment(base) + f.Ext, nil
}

// Missing reports the plain (non-conditional) tokens in template that have
// no value in f, in template order and deduplicated — that is, exactly the
// tokens Render would replace with an "Unknown …" label.
//
// It is the test for "this file's metadata cannot fill this template", which
// is what the upload commit and organize both use to divert a file to the
// library's inbox instead of scattering Unknown directories through the tree.
//
// Two exclusions are deliberate:
//
//   - Conditional format codes never appear. {month"/"} collapsing on a file
//     tagged with only a year is a truncation the template explicitly asked
//     for, not a gap — the level disappears and the file still lands where it
//     belongs.
//   - rating and track never appear. They render 0 when unset rather than an
//     Unknown label, so an unrated video is placed, not diverted.
//
// A value that scrubs away entirely (a title with no Latin transliteration)
// counts as missing, because that is precisely the case where Render falls
// back to a label rather than to the value.
//
// It assumes a Validate-clean template, as Render does; an unknown token in
// the template is ignored here and rejected there.
func Missing(template string, f Fields) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range tokenRe.FindAllStringSubmatch(template, -1) {
		prefix, token, suffix := m[1], m[2], m[3]
		if prefix != "" || suffix != "" {
			continue // conditional: collapses by design
		}
		if !allowed[token] || seen[token] {
			continue
		}
		if scrub(f.value(token)) == "" {
			seen[token] = true
			out = append(out, token)
		}
	}
	return out
}

// ErrBadExt means Fields.Ext contains something that must never reach a
// path.
var ErrBadExt = errors.New("layout: unusable file extension")

// checkExt guards the one field Render does not scrub.
//
// Every token value goes through scrub and every segment through
// finalizeSegment, but Ext is appended verbatim — it has to be, because it
// is the one part of the name that must survive byte for byte for the file
// to keep its type. That makes it the single unsanitized input to a path,
// and fsmove.Reserve joins the result to a library root, so a separator or
// a ".." here would place the file outside the library.
//
// It **rejects rather than rewrites**, on purpose. Every caller today
// derives Ext from filepath.Ext, which cannot return a separator, so this
// never fires in practice; silently rewriting instead would risk quietly
// changing the destination of a real file whose extension is merely
// unusual, which is a data-affecting change to fix a hazard that is not
// currently reachable. Fail closed, loudly, and leave legitimate
// extensions untouched.
func checkExt(ext string) error {
	if ext == "" {
		return nil
	}
	if strings.ContainsAny(ext, `/\`) || strings.Contains(ext, "..") {
		return fmt.Errorf("%w: %q", ErrBadExt, ext)
	}
	for _, r := range ext {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: %q", ErrBadExt, ext)
		}
	}
	return nil
}

// fallbackLabels maps a token to the label used when its value is empty,
// so a missing album reads "Unknown Album" rather than a bare "Unknown"
// (Plex-friendly, and unambiguous when several tokens share a segment).
var fallbackLabels = map[string]string{
	"title":          "Unknown Title",
	"artist":         "Unknown Artist",
	"album":          "Unknown Album",
	"album_artist":   "Unknown Artist",
	"genre":          "Unknown Genre",
	"comment":        "Unknown Comment",
	"date":           "Unknown Date",
	"year":           "Unknown Year",
	"month":          "Unknown Month",
	"catalog_number": "Unknown Catalog Number",
	"filename":       "Unknown Filename",
}

// fallbackLabel returns the per-token "Unknown X" label, or a bare
// "Unknown" for tokens without a specific one. Numeric tokens
// (rating/track) never reach here — they render "0" when unset.
func fallbackLabel(token string) string {
	if l, ok := fallbackLabels[token]; ok {
		return l
	}
	return "Unknown"
}

// tokenEmpty reports whether a token has no meaningful value, for the
// conditional-affix collapse. Unlike the plain path (which coerces unset
// track/rating to "0"), here track/rating <= 0 count as empty, and text
// tokens are empty when they scrub to nothing.
func (f Fields) tokenEmpty(token string) bool {
	switch token {
	case "rating":
		return f.Rating <= 0
	case "track":
		return f.Track <= 0
	}
	return scrub(f.value(token)) == ""
}

// value returns the raw string for a (known) token. Missing values are
// returned empty and become a per-token "Unknown X" label in Render;
// rating/track render 0 when unset. album_artist falls back to artist.
func (f Fields) value(token string) string {
	switch token {
	case "title":
		return f.Title
	case "artist":
		return f.Artist
	case "album":
		return f.Album
	case "album_artist":
		// Fall back to the track artist when no distinct album-artist tag
		// is set — the common case (only compilations set album_artist),
		// matching Plex/Picard/beets. The "Unknown Artist" label applies
		// only when both are absent.
		if f.AlbumArtist != "" {
			return f.AlbumArtist
		}
		return f.Artist
	case "genre":
		return f.Genre
	case "comment":
		return f.Comment
	case "date":
		return f.Date
	case "catalog_number":
		return f.CatalogNumber
	case "year":
		return yearOf(f.Date)
	case "month":
		return monthOf(f.Date)
	case "filename":
		return f.Base
	case "rating":
		if f.Rating < 0 {
			return "0"
		}
		return strconv.Itoa(f.Rating)
	case "track":
		if f.Track < 0 {
			return "0"
		}
		return strconv.Itoa(f.Track)
	}
	return ""
}

// yearOf returns the leading 4-digit year of a date string, or "" (which
// Render turns into the "Unknown Year" fallback).
func yearOf(date string) string {
	d := strings.TrimSpace(date)
	if len(d) >= 4 && isDigits(d[:4]) {
		return d[:4]
	}
	return ""
}

// monthOf returns the zero-padded 2-digit month of a date string, or ""
// when the date carries no month (a bare "2021") or an out-of-range one.
// It accepts the separators the extractors produce — "2021-06-18"
// (photometa's normalized form) and EXIF's raw "2021:06:18" — plus a
// compact "202106". A missing month is the common case for a video or
// audio file tagged with only a year, which is why it is optional: pair
// it with a conditional affix ({month"/"}) to drop the level entirely.
func monthOf(date string) string {
	d := strings.TrimSpace(date)
	if yearOf(d) == "" {
		return ""
	}
	rest := d[4:]
	if len(rest) > 0 && (rest[0] == '-' || rest[0] == ':' || rest[0] == '/' || rest[0] == '.') {
		rest = rest[1:]
	}
	if len(rest) < 2 || !isDigits(rest[:2]) {
		return ""
	}
	if m, _ := strconv.Atoi(rest[:2]); m < 1 || m > 12 {
		return ""
	}
	return rest[:2]
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}

// foldMap transliterates common non-ASCII Latin letters to ASCII so
// accented names stay readable (é→e, ö→o, ß→ss). It covers Latin-1
// Supplement and common Latin Extended-A letters; a value may be
// multi-character (ß→ss, æ→ae). Any non-ASCII rune absent here has no
// ASCII fold and is treated as disallowed by scrub — so a purely
// non-Latin name (e.g. CJK) collapses to the Unknown fallback.
var foldMap = map[rune]string{
	// Latin-1 Supplement (U+00C0–U+00FF).
	'À': "A", 'Á': "A", 'Â': "A", 'Ã': "A", 'Ä': "A", 'Å': "A", 'Æ': "AE",
	'Ç': "C", 'È': "E", 'É': "E", 'Ê': "E", 'Ë': "E",
	'Ì': "I", 'Í': "I", 'Î': "I", 'Ï': "I",
	'Ð': "D", 'Ñ': "N",
	'Ò': "O", 'Ó': "O", 'Ô': "O", 'Õ': "O", 'Ö': "O", 'Ø': "O",
	'Ù': "U", 'Ú': "U", 'Û': "U", 'Ü': "U", 'Ý': "Y", 'Þ': "TH", 'ß': "ss",
	'à': "a", 'á': "a", 'â': "a", 'ã': "a", 'ä': "a", 'å': "a", 'æ': "ae",
	'ç': "c", 'è': "e", 'é': "e", 'ê': "e", 'ë': "e",
	'ì': "i", 'í': "i", 'î': "i", 'ï': "i",
	'ð': "d", 'ñ': "n",
	'ò': "o", 'ó': "o", 'ô': "o", 'õ': "o", 'ö': "o", 'ø': "o",
	'ù': "u", 'ú': "u", 'û': "u", 'ü': "u", 'ý': "y", 'þ': "th", 'ÿ': "y",
	// Common Latin Extended-A (Central/Eastern European, Turkish, Baltic).
	'Ā': "A", 'ā': "a", 'Ă': "A", 'ă': "a", 'Ą': "A", 'ą': "a",
	'Ć': "C", 'ć': "c", 'Č': "C", 'č': "c",
	'Ď': "D", 'ď': "d", 'Đ': "D", 'đ': "d",
	'Ē': "E", 'ē': "e", 'Ė': "E", 'ė': "e", 'Ę': "E", 'ę': "e", 'Ě': "E", 'ě': "e",
	'Ğ': "G", 'ğ': "g",
	'Ī': "I", 'ī': "i", 'Į': "I", 'į': "i", 'İ': "I", 'ı': "i",
	'Ķ': "K", 'ķ': "k",
	'Ł': "L", 'ł': "l", 'Ĺ': "L", 'ĺ': "l", 'Ľ': "L", 'ľ': "l",
	'Ń': "N", 'ń': "n", 'Ň': "N", 'ň': "n", 'Ņ': "N", 'ņ': "n",
	'Ō': "O", 'ō': "o", 'Ő': "O", 'ő': "o", 'Œ': "OE", 'œ': "oe",
	'Ŕ': "R", 'ŕ': "r", 'Ř': "R", 'ř': "r",
	'Ś': "S", 'ś': "s", 'Š': "S", 'š': "s", 'Ş': "S", 'ş': "s",
	'Ť': "T", 'ť': "t", 'Ţ': "T", 'ţ': "t",
	'Ū': "U", 'ū': "u", 'Ů': "U", 'ů': "u", 'Ű': "U", 'ű': "u",
	'Ź': "Z", 'ź': "z", 'Ż': "Z", 'ż': "z", 'Ž': "Z", 'ž': "z",
}

// isAllowed reports whether a rune may appear verbatim in a path segment:
// ASCII letters/digits, space, and the small set of punctuation that is
// safe on every target filesystem (Windows/macOS/Linux, exFAT) and
// readable for names — dash, underscore, period, and parentheses.
func isAllowed(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == ' ' || r == '-' || r == '_' || r == '.' || r == '(' || r == ')':
		return true
	}
	return false
}

// scrub normalizes a token value into one path segment: allowed runes are
// kept, typographic dashes become "-", accented Latin letters are folded
// to ASCII (foldMap), and every other character — symbols, punctuation
// (incl. apostrophe), and unmappable/non-Latin runes — becomes a space.
// Whitespace runs then collapse to a single space and are trimmed. An
// empty result stays empty; Render substitutes a per-token fallback.
func scrub(v string) string {
	var b strings.Builder
	for _, r := range v {
		switch {
		case isAllowed(r):
			b.WriteRune(r)
		case r == '–' || r == '—' || r == '―' || r == '‐' || r == '‑':
			b.WriteByte('-')
		default:
			if fold, ok := foldMap[r]; ok {
				b.WriteString(fold)
			} else {
				b.WriteByte(' ')
			}
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// reservedNames are Windows reserved device names; a file or directory so
// named (case-insensitive, with or without extension) is invalid there.
var reservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// maxSegment caps a single path component so a pathological title cannot
// blow past filesystem name limits (~255). ASCII after scrub, so runes
// ≈ bytes.
const maxSegment = 200

// finalizeSegment guarantees a safe, portable, non-traversing segment.
// Trimming leading/trailing dots and spaces satisfies Windows' rules and
// doubles as the traversal guard ("."/".."/pure-dot → empty → Unknown),
// while internal dots are kept (R.E.M. → R.E.M). Reserved Windows device
// names are suffixed so they can't form, and an over-long segment is
// capped.
func finalizeSegment(seg string) string {
	s := strings.Trim(seg, " .")
	if len(s) > maxSegment {
		s = strings.Trim(s[:maxSegment], " .")
	}
	if s == "" {
		return "Unknown"
	}
	if reservedNames[strings.ToUpper(s)] {
		return s + "_"
	}
	return s
}

func allowedList() string {
	keys := make([]string, 0, len(allowed))
	for k := range allowed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}
