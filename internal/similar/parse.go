package similar

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
)

// Group is one set of files czkawka considers similar. The first member is
// the one the others were measured against, so its Difference is always 0.
type Group struct {
	Files []Entry `json:"files"`
}

// Entry is one file in a group, normalized across the three kinds. Fields a
// given kind does not report stay zero: photos carry dimensions but no
// duration, audio carries tags but no dimensions, video carries both.
type Entry struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified"` // unix seconds
	// Difference is the perceptual distance from the group's first member,
	// on the same 0-40 scale as Options.MaxDifference. Reported for photos
	// only — czkawka's video and music results carry no per-file score — so
	// it is 0 for every other kind and must not be read as "identical".
	Difference int `json:"difference,omitempty"`

	Width    int     `json:"width,omitempty"`
	Height   int     `json:"height,omitempty"`
	Duration float64 `json:"duration,omitempty"` // seconds
	Codec    string  `json:"codec,omitempty"`
	Bitrate  int64   `json:"bitrate,omitempty"`

	Title  string `json:"title,omitempty"`
	Artist string `json:"artist,omitempty"`
	Genre  string `json:"genre,omitempty"`
	Year   string `json:"year,omitempty"`
}

// The raw shapes czkawka serializes, one per subcommand. Only the fields we
// keep are declared: encoding/json skips the rest without allocating, which
// is what keeps the video signatures (tens of KiB of hash bits per file, by
// far the bulk of the document) out of memory.
//
// Field names and types are taken from real czkawka 12.0.1 output, captured
// in testdata/. Two of them are not what the Rust type names suggest:
// music's "year" is a string, not a number, and video's "bitrate" is bits per
// second while music's is kbit/s.

type rawImage struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	Modified   int64  `json:"modified_date"`
	Difference int    `json:"difference"`
}

type rawVideo struct {
	Path     string  `json:"path"`
	Size     int64   `json:"size"`
	Modified int64   `json:"modified_date"`
	Width    int     `json:"width"`
	Height   int     `json:"height"`
	Duration float64 `json:"duration"`
	Codec    string  `json:"codec"`
	Bitrate  int64   `json:"bitrate"`
}

type rawMusic struct {
	Path     string  `json:"path"`
	Size     int64   `json:"size"`
	Modified int64   `json:"modified_date"`
	Title    string  `json:"track_title"`
	Artist   string  `json:"track_artist"`
	Genre    string  `json:"genre"`
	Year     string  `json:"year"`
	Length   float64 `json:"length"`
	Bitrate  int64   `json:"bitrate"`
}

func (r rawImage) entry() Entry {
	return Entry{Path: r.Path, Size: r.Size, Modified: r.Modified,
		Width: r.Width, Height: r.Height, Difference: r.Difference}
}

func (r rawVideo) entry() Entry {
	return Entry{Path: r.Path, Size: r.Size, Modified: r.Modified,
		Width: r.Width, Height: r.Height, Duration: r.Duration,
		Codec: r.Codec, Bitrate: r.Bitrate}
}

func (r rawMusic) entry() Entry {
	return Entry{Path: r.Path, Size: r.Size, Modified: r.Modified,
		Duration: r.Length, Bitrate: r.Bitrate,
		Title: r.Title, Artist: r.Artist, Genre: r.Genre, Year: r.Year}
}

// parseFile reads czkawka's JSON output for one kind.
func parseFile(path, kind string) ([]Group, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("similar: read results: %w", err)
	}
	defer f.Close()
	return Parse(f, kind)
}

// Parse decodes czkawka's result document: a top-level array of groups, each
// an array of file entries.
//
// It decodes one group at a time rather than unmarshalling the whole
// document, because the video shape embeds a full visual signature per file.
// A library with a few thousand matched videos would otherwise mean holding
// tens of megabytes of hash bits we discard immediately.
func Parse(r io.Reader, kind string) ([]Group, error) {
	if _, ok := subcommand(kind); !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedKind, kind)
	}
	dec := json.NewDecoder(r)

	// Opening bracket of the outer array. An empty document is a scan that
	// found nothing, not a malformed result.
	tok, err := dec.Token()
	if err == io.EOF {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("similar: parse results: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, fmt.Errorf("similar: parse results: expected a JSON array, got %v", tok)
	}

	var groups []Group
	for dec.More() {
		files, err := decodeGroup(dec, kind)
		if err != nil {
			return nil, err
		}
		// A group of one is not a similarity match; czkawka does not emit
		// them, but a defensive skip keeps a degenerate group out of the UI.
		if len(files) < 2 {
			continue
		}
		groups = append(groups, Group{Files: files})
	}
	return groups, nil
}

// decodeGroup decodes the next group in the array as the raw shape for kind
// and converts it to entries.
func decodeGroup(dec *json.Decoder, kind string) ([]Entry, error) {
	fail := func(err error) ([]Entry, error) {
		return nil, fmt.Errorf("similar: parse %s results: %w", kind, err)
	}
	switch kind {
	case KindPhoto:
		var raw []rawImage
		if err := dec.Decode(&raw); err != nil {
			return fail(err)
		}
		return convert(raw, rawImage.entry), nil
	case KindVideo:
		var raw []rawVideo
		if err := dec.Decode(&raw); err != nil {
			return fail(err)
		}
		return convert(raw, rawVideo.entry), nil
	default: // KindAudio; the kind was validated by Parse.
		var raw []rawMusic
		if err := dec.Decode(&raw); err != nil {
			return fail(err)
		}
		return convert(raw, rawMusic.entry), nil
	}
}

func convert[T any](raw []T, to func(T) Entry) []Entry {
	out := make([]Entry, 0, len(raw))
	for _, r := range raw {
		e := to(r)
		// czkawka reports an entry per file it managed to read; anything
		// without a path is unusable to us, since the path is the only
		// handle we have for mapping it back to a record.
		if e.Path == "" {
			continue
		}
		out = append(out, e)
	}
	return out
}
