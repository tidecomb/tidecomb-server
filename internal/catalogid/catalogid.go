package catalogid

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Record field names, inside the audio subdocument.
const (
	FieldMusicBrainzReleaseGroup = "musicbrainz_releasegroup_id"
	FieldITunesCollection        = "itunes_collection_id"
)

// Tag keys as they appear in the file.
const (
	// MusicBrainzTag is Picard's name: the ID3 TXXX description and the MP4
	// freeform (----:com.apple.iTunes:…) name.
	MusicBrainzTag = "MusicBrainz Release Group Id"
	// MusicBrainzVorbis is Picard's Vorbis comment key.
	MusicBrainzVorbis = "MUSICBRAINZ_RELEASEGROUPID"
	// ITunesTag is Tidecomb's own key for the iTunes collection id, the same
	// in every format.
	ITunesTag = "TIDECOMB_ITUNES_COLLECTION_ID"
)

// Format is the tag format an id is written in.
type Format int

const (
	FormatNone   Format = iota
	FormatID3           // mp3
	FormatMP4           // m4a, m4b
	FormatVorbis        // flac
)

// FormatOf picks the format by extension, as kid3 (TagLib) picks its writer.
func FormatOf(path string) Format {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		return FormatID3
	case ".m4a", ".m4b":
		return FormatMP4
	case ".flac":
		return FormatVorbis
	}
	return FormatNone
}

// Supported reports whether ids may be written to path.
func Supported(path string) bool { return FormatOf(path) != FormatNone }

// Frame returns the kid3-cli frame name that writes field's conventional key
// in format f, or "" when there is none. See the package doc for why the
// MusicBrainz name differs for Vorbis.
func Frame(f Format, field string) string {
	if f == FormatNone {
		return ""
	}
	switch field {
	case FieldMusicBrainzReleaseGroup:
		if f == FormatVorbis {
			return MusicBrainzVorbis
		}
		return MusicBrainzTag
	case FieldITunesCollection:
		return ITunesTag
	}
	return ""
}

var (
	mbid   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	digits = regexp.MustCompile(`^[0-9]{1,15}$`)
)

// ValidMusicBrainz reports whether s is a lowercase UUID.
func ValidMusicBrainz(s string) bool { return mbid.MatchString(s) }

// ValidITunes reports whether s is 1-15 ASCII digits.
func ValidITunes(s string) bool { return digits.MatchString(s) }

// Valid reports whether v is a writable value for field.
func Valid(field, v string) bool {
	switch field {
	case FieldMusicBrainzReleaseGroup:
		return ValidMusicBrainz(v)
	case FieldITunesCollection:
		return ValidITunes(v)
	}
	return false
}

// IDs is what a file carries; an empty field means none (or an invalid one).
type IDs struct {
	MusicBrainzReleaseGroup string
	ITunesCollection        string
}

// normalize trims a value read from a file and lower-cases a UUID, returning
// "" for anything that is not a valid id.
func normalize(field, raw string) string {
	v := strings.TrimSpace(raw)
	if field == FieldMusicBrainzReleaseGroup {
		v = strings.ToLower(v)
	}
	if !Valid(field, v) {
		return ""
	}
	return v
}

// probeMusicBrainz are ffprobe's (lower-cased) keys for the MusicBrainz id:
// Picard's TXXX description (mp3, and the MP4 freeform name, which ffprobe
// also reports), Picard's Vorbis key, and the spaced key kid3 writes into
// flac when handed Picard's name, so a file tagged that way still reads.
var probeMusicBrainz = []string{
	strings.ToLower(MusicBrainzTag),
	strings.ToLower(MusicBrainzVorbis),
}

// FromProbe reads the ids from ffprobe's format tags (keys lower-cased, as
// internal/mediainfo stores them).
func FromProbe(tags map[string]string) IDs {
	var ids IDs
	for _, k := range probeMusicBrainz {
		if v := normalize(FieldMusicBrainzReleaseGroup, tags[k]); v != "" {
			ids.MusicBrainzReleaseGroup = v
			break
		}
	}
	ids.ITunesCollection = normalize(FieldITunesCollection, tags[strings.ToLower(ITunesTag)])
	return ids
}

// FromFreeform reads the ids from internal/mp4tags' freeform atoms (names
// upper-cased, mean ignored).
func FromFreeform(ff map[string]string) IDs {
	return IDs{
		MusicBrainzReleaseGroup: normalize(FieldMusicBrainzReleaseGroup, ff[strings.ToUpper(MusicBrainzTag)]),
		ITunesCollection:        normalize(FieldITunesCollection, ff[ITunesTag]),
	}
}

// Or fills each empty id of a from b.
func (a IDs) Or(b IDs) IDs {
	if a.MusicBrainzReleaseGroup == "" {
		a.MusicBrainzReleaseGroup = b.MusicBrainzReleaseGroup
	}
	if a.ITunesCollection == "" {
		a.ITunesCollection = b.ITunesCollection
	}
	return a
}
