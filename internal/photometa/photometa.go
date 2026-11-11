// Package photometa extracts photo metadata (EXIF + XMP) by shelling
// out to exiftool, the photo-side analog of ffprobe. One batched
// invocation covers JPEG and HEIC alike, and XMP Rating (the
// cross-tool 0-5 star standard written by Lightroom/digiKam/Windows)
// is read from the file itself.
package photometa

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// Meta is the metadata for one photo. Pointer fields are nil when the
// tag is absent.
type Meta struct {
	SourceFile  string
	Title       string
	Description string
	Date        string // normalized "YYYY-MM-DD HH:MM:SS" from DateTimeOriginal
	Camera      string
	Rating      *int // XMP Rating 0-5
	Width       int
	Height      int
	GPSLat      *float64
	GPSLon      *float64
	Altitude    *float64 // meters; negative below sea level
	Direction   *float64 // GPSImgDirection: compass heading the camera faced, degrees
	Accuracy    *float64 // GPSHPositioningError: horizontal accuracy, meters
	// Resolved place name, when the file carries one (XMP/IPTC location
	// tags — cameras/apps that reverse-geocode; empty for raw iPhone
	// files, which store only GPS coordinates).
	City        string
	State       string
	Country     string
	CountryCode string
	Sublocation string
	// Keywords are the IPTC/XMP dc:subject tags on the file; exiftool
	// returns them as a list. Not normalized here — internal/keywords owns
	// that, applied where the value is stored.
	Keywords []string
}

// Available reports whether exiftool can be found on PATH.
func Available() bool {
	_, err := exec.LookPath("exiftool")
	return err == nil
}

// Extract runs exiftool over a batch of files. Files exiftool cannot
// read are simply absent from the result; callers match entries to
// inputs via SourceFile.
func Extract(paths []string) ([]Meta, error) {
	metas, _, err := ExtractDiag(paths)
	return metas, err
}

// ExtractDiag is Extract plus exiftool's own complaints, one per line, for
// callers that need to explain a file's absence from the result rather than
// just note it. Lines are returned verbatim and typically name the file
// ("Error: File format error - /media/x.jpg"), so a caller can attribute one
// to the input it is missing metadata for.
func ExtractDiag(paths []string) ([]Meta, []string, error) {
	args := []string{
		// Deliberately not -q: exiftool's warnings are the only account of
		// why a file is missing from the JSON, and the scan records them.
		"-json", "-n",
		"-DateTimeOriginal", "-Rating", "-Title",
		"-ImageDescription", "-Description", "-Model",
		"-ImageWidth", "-ImageHeight",
		"-GPSLatitude", "-GPSLongitude",
		"-GPSAltitude", "-GPSAltitudeRef",
		"-GPSImgDirection", "-GPSHPositioningError",
		// User-defined keyword tags. MWG:Keywords is the Metadata Working
		// Group composite that reconciles IPTC:Keywords and XMP-dc:Subject
		// (and Photoshop) into one list — the same convention photowrite
		// writes. It matters that this is the composite, not IPTC's
		// -Keywords: exiftool writes XMP-dc:Subject for XMP-only formats
		// (PNG screenshots, HEIC), which -Keywords does not read back. With
		// -json it returns a list (or a bare string for one value — Parse
		// handles both).
		"-MWG:Keywords",
		// Resolved place name across the three location standards (IPTC
		// Extension LocationCreated, IPTC-IIM, XMP photoshop). The flat
		// -State/-Country names only cover XMP, so IPTC's oddly-named
		// Province-State / Country-PrimaryLocationName are requested too.
		"-LocationCreatedCity", "-City",
		"-LocationCreatedProvinceState", "-Province-State", "-State",
		"-LocationCreatedCountryName", "-Country-PrimaryLocationName", "-Country",
		"-LocationCreatedCountryCode", "-Country-PrimaryLocationCode", "-CountryCode",
		"-LocationCreatedSublocation", "-Sub-location", "-Location",
	}
	args = append(args, paths...)
	// exiftool exits non-zero if any single file failed; output for
	// the readable files is still valid JSON, so parse regardless.
	cmd := exec.Command("exiftool", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	diag := diagLines(stderr.String())
	if len(out) == 0 {
		if err == nil {
			err = fmt.Errorf("no output")
		}
		return nil, diag, fmt.Errorf("exiftool produced no output for %d file(s): %s",
			len(paths), toolMessage(stderr.String(), err))
	}
	metas, recDiag, perr := parseRecords(out)
	// A record we could not decode is reported like any other per-file
	// complaint, so scan.photoUpdate can attribute it to that one file.
	diag = append(diag, recDiag...)
	return metas, diag, perr
}

// diagLines splits exiftool's stderr into non-empty trimmed lines.
func diagLines(stderr string) []string {
	var out []string
	for _, ln := range strings.Split(stderr, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			out = append(out, ln)
		}
	}
	return out
}

// maxToolMessage bounds how much of a tool's stderr is kept; these strings
// are persisted per file and shown in the dashboard.
const maxToolMessage = 300

// toolMessage renders a failed exec as a one-line explanation: the tool's own
// stderr when it said something, else the exec error.
func toolMessage(stderr string, err error) string {
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		return err.Error()
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > maxToolMessage {
		msg = msg[:maxToolMessage] + "…"
	}
	return msg
}

// flexString is a tag exiftool may render as something other than a JSON
// string.
//
// ⚠️ `-json` types a value from what it *contains*, not from what the tag is
// declared to hold. A Description of "0", or a Title of "2004", comes back as
// a bare JSON number, and a strict `string` field then fails to decode. Real
// libraries are full of this: scanned photos and files touched by old software
// carry numeric junk in text tags, and it is not the scanner's business to
// refuse them — the value is still a string as far as everything downstream is
// concerned.
//
// Booleans are accepted for the same reason; exiftool emits them for a handful
// of tags and could plausibly reach one of these.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || string(b) == "null" {
		*f = ""
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	// A number or a boolean: keep exiftool's own rendering rather than
	// reformatting it, so what is indexed is what the file says.
	*f = flexString(strings.TrimSpace(string(b)))
	return nil
}

type rawMeta struct {
	SourceFile           flexString `json:"SourceFile"`
	DateTimeOriginal     flexString `json:"DateTimeOriginal"`
	Rating               *float64   `json:"Rating"`
	Title                flexString `json:"Title"`
	ImageDescription     flexString `json:"ImageDescription"`
	Description          flexString `json:"Description"`
	Model                flexString `json:"Model"`
	ImageWidth           int        `json:"ImageWidth"`
	ImageHeight          int        `json:"ImageHeight"`
	GPSLatitude          *float64   `json:"GPSLatitude"`
	GPSLongitude         *float64   `json:"GPSLongitude"`
	GPSAltitude          *float64   `json:"GPSAltitude"`
	GPSAltitudeRef       *int       `json:"GPSAltitudeRef"` // 0 = above sea level, 1 = below
	GPSImgDirection      *float64   `json:"GPSImgDirection"`
	GPSHPositioningError *float64   `json:"GPSHPositioningError"`
	// Location fields across all three standards; picked by priority in
	// Parse (LocationCreated → IPTC-IIM → XMP-photoshop).
	LocationCreatedCity          flexString `json:"LocationCreatedCity"`
	City                         flexString `json:"City"`
	LocationCreatedProvinceState flexString `json:"LocationCreatedProvinceState"`
	ProvinceState                flexString `json:"Province-State"`
	State                        flexString `json:"State"`
	LocationCreatedCountryName   flexString `json:"LocationCreatedCountryName"`
	CountryPrimaryLocationName   flexString `json:"Country-PrimaryLocationName"`
	Country                      flexString `json:"Country"`
	LocationCreatedCountryCode   flexString `json:"LocationCreatedCountryCode"`
	CountryPrimaryLocationCode   flexString `json:"Country-PrimaryLocationCode"`
	CountryCode                  flexString `json:"CountryCode"`
	LocationCreatedSublocation   flexString `json:"LocationCreatedSublocation"`
	SubLocation                  flexString `json:"Sub-location"`
	Location                     flexString `json:"Location"`
	// exiftool renders a multi-valued tag as a JSON array and a
	// single-valued one as a bare string; keep it raw and normalize both
	// shapes in decodeKeywords.
	Keywords json.RawMessage `json:"Keywords"`
}

// Parse decodes exiftool -json -n output.
func Parse(data []byte) ([]Meta, error) {
	metas, _, err := parseRecords(data)
	return metas, err
}

// parseRecords decodes the output one record at a time and reports the ones
// it could not, as diagnostic lines in exiftool's own
// "Error: <message> - <path>" shape so a caller can attribute them per file.
//
// ⚠️ **One record at a time, not one array.** Decoding the whole array in a
// single Unmarshal means any record the decoder trips over fails all of them —
// and a batch is up to photoBatchSize (48) files, so a couple of odd photos
// reported as ~100 files that "could not be read". That is the bug this shape
// exists to prevent: a file with unreadable metadata is a fact about that
// file, not about the 47 that happened to be scanned beside it.
//
// An error is returned only when the output as a whole is not a JSON array,
// which means exiftool itself failed rather than one file being odd.
func parseRecords(data []byte) ([]Meta, []string, error) {
	var records []json.RawMessage
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, nil, fmt.Errorf("parsing exiftool output: %w", err)
	}
	var diag []string
	raws := make([]rawMeta, 0, len(records))
	for _, rec := range records {
		var r rawMeta
		if err := json.Unmarshal(rec, &r); err != nil {
			// Recover just the path, so the file can be named even though
			// the rest of its record could not be understood.
			var ident struct {
				SourceFile string `json:"SourceFile"`
			}
			_ = json.Unmarshal(rec, &ident)
			path := ident.SourceFile
			if path == "" {
				path = "(unknown file)"
			}
			diag = append(diag, fmt.Sprintf("Error: unreadable metadata (%v) - %s", err, path))
			continue
		}
		raws = append(raws, r)
	}

	metas := make([]Meta, 0, len(raws))
	for _, r := range raws {
		m := Meta{
			SourceFile:  string(r.SourceFile),
			Title:       string(r.Title),
			Description: string(r.ImageDescription),
			Date:        normalizeDate(string(r.DateTimeOriginal)),
			Camera:      string(r.Model),
			Width:       r.ImageWidth,
			Height:      r.ImageHeight,
			GPSLat:      r.GPSLatitude,
			GPSLon:      r.GPSLongitude,
			Direction:   r.GPSImgDirection,
			Accuracy:    r.GPSHPositioningError,
			// Prefer the structured IPTC Extension value, then IPTC-IIM,
			// then flat XMP-photoshop.
			City:        firstNonEmpty(r.LocationCreatedCity, r.City),
			State:       firstNonEmpty(r.LocationCreatedProvinceState, r.ProvinceState, r.State),
			Country:     firstNonEmpty(r.LocationCreatedCountryName, r.CountryPrimaryLocationName, r.Country),
			CountryCode: firstNonEmpty(r.LocationCreatedCountryCode, r.CountryPrimaryLocationCode, r.CountryCode),
			Sublocation: firstNonEmpty(r.LocationCreatedSublocation, r.SubLocation, r.Location),
			Keywords:    decodeKeywords(r.Keywords),
		}
		if m.Description == "" {
			m.Description = string(r.Description)
		}
		// exiftool -n reports altitude as an unsigned magnitude with a
		// separate ref (1 = below sea level); fold the sign back in.
		if r.GPSAltitude != nil {
			alt := *r.GPSAltitude
			if r.GPSAltitudeRef != nil && *r.GPSAltitudeRef == 1 {
				alt = -alt
			}
			m.Altitude = &alt
		}
		if r.Rating != nil {
			stars := int(*r.Rating)
			if stars >= 0 && stars <= 5 {
				m.Rating = &stars
			}
		}
		metas = append(metas, m)
	}
	return metas, diag, nil
}

// decodeKeywords normalizes exiftool's two renderings of the Keywords tag
// — a JSON array for several values, a bare string for one — into a slice.
// Absent/empty yields nil. Values are returned as-is; internal/keywords
// canonicalizes them where they are stored.
func decodeKeywords(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil && one != "" {
		return []string{one}
	}
	return nil
}

// firstNonEmpty returns the first non-empty string, or "".
func firstNonEmpty(vals ...flexString) string {
	for _, v := range vals {
		if v != "" {
			return string(v)
		}
	}
	return ""
}

// normalizeDate converts EXIF "YYYY:MM:DD HH:MM:SS" to
// "YYYY-MM-DD HH:MM:SS"; other shapes pass through unchanged.
func normalizeDate(s string) string {
	if len(s) >= 10 && s[4] == ':' && s[7] == ':' {
		return s[:4] + "-" + s[5:7] + "-" + s[8:10] + s[10:]
	}
	return strings.TrimSpace(s)
}
