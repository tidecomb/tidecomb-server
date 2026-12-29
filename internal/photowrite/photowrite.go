// Package photowrite writes descriptive metadata (EXIF + XMP) back into
// photo files by shelling out to exiftool.
//
// It is the write-side counterpart to internal/photometa, which reads the
// same tags, and the photo-side analog of internal/tagwrite. Only fields
// photometa reads back are writable here — otherwise an edit would appear
// to succeed and then vanish on the next rescan, since the file is the
// source of truth and the index is derived from it.
//
// Why exiftool here when internal/tagwrite rejected it for video: exiftool's
// -overwrite_original copies the whole file to a temp and renames it, which
// is seconds-to-minutes on a multi-hundred-MB video (and much worse on
// exFAT). Photos are single-digit MB, so that cost is irrelevant — and
// exiftool is already a hard runtime dependency and the reader for exactly
// these tags, so writes round-trip through photometa by construction.
//
// exiftool with -q is silent and exits 0 on success; on failure it exits
// non-zero and prints one "Error: <message> - <path>" line per bad file,
// which is what WriteBatch attributes back to individual paths.
package photowrite

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/geo"
	"github.com/tidecomb/tidecomb-server/internal/photometa"
	"github.com/tidecomb/tidecomb-server/internal/tagnormalize"
)

// Fields is the set of editable photo tags. A nil pointer means "leave
// this tag unchanged"; a non-nil pointer means "write this value", where
// an empty string clears (removes) the tag. Rating is 0-5 stars, with 0
// clearing the rating.
//
// The set is deliberately narrower than tagwrite.Fields: artist, album,
// album_artist, genre and catalog_number are never read by photometa, and
// album is synthesized from the parent directory by scan.albumFromPath
// rather than stored in the file, so none of them can round-trip.
type Fields struct {
	Title    *string
	Comment  *string
	Date     *string
	Rating   *int
	Keywords *[]string // nil = leave unchanged; non-nil = replace the whole list (empty = clear)
	// GPS is the capture location as the user typed it, latitude first, in
	// the form internal/geo.ParseCoordinates accepts. An empty string clears
	// it, like every other field here.
	//
	// It stays one string rather than becoming a lat/lon pair for the same
	// reason the UI offers one field: the value is pasted as a unit. Keeping
	// it in that form until the last moment also means exactly one place
	// interprets the lat/lon order — internal/geo — which is what stops a
	// silent transposition. See the ordering note in internal/geo/coords.go.
	GPS *string
}

// batchSize bounds how many paths go into one exiftool invocation. Paths
// are passed as argv (not an -@ argfile, whose line format treats a
// leading '#' as a comment and trims trailing whitespace, both of which
// are legal in a filename), so this only needs to stay well clear of
// ARG_MAX — 48 matches the photoBatchSize precedent on the read side.
const batchSize = 48

// Available reports whether exiftool can be found on PATH. It delegates to
// photometa so the reader and writer can never disagree about the tool.
func Available() bool { return photometa.Available() }

// Empty reports whether f requests no changes at all, so callers can skip
// the exec entirely.
func (f Fields) Empty() bool {
	return f.Title == nil && f.Comment == nil && f.Date == nil && f.Rating == nil &&
		f.Keywords == nil && f.GPS == nil
}

// Validate reports whether f can be written, without touching any file.
// Callers use it to reject a bad request (400) before attempting a write
// (which would otherwise surface as a generic write failure).
func (f Fields) Validate() error {
	_, err := f.assignments()
	return err
}

// assignments builds the exiftool "-TAG=value" arguments for the requested
// edits. An empty value deletes the tag, which is exiftool's own
// convention and matches the "empty string clears" semantics of the
// video/audio path.
func (f Fields) assignments() ([]string, error) {
	var args []string
	if f.Title != nil {
		// Group-less: resolves to XMP-dc:Title, which is what photometa's
		// -Title reads back.
		args = append(args, "-Title="+*f.Title)
	}
	if f.Comment != nil {
		// Both groups on purpose. photometa.Parse prefers EXIF
		// ImageDescription and only falls back to XMP Description, so
		// writing XMP alone is silently shadowed by any pre-existing EXIF
		// value and the edit looks like it did nothing.
		args = append(args,
			"-EXIF:ImageDescription="+*f.Comment,
			"-XMP-dc:Description="+*f.Comment,
		)
	}
	if f.Date != nil {
		d, err := toEXIFDate(*f.Date)
		if err != nil {
			return nil, err
		}
		// CreateDate is written alongside DateTimeOriginal so the two
		// capture timestamps cannot end up contradicting each other;
		// photometa reads DateTimeOriginal. ModifyDate is left alone — it
		// describes the file, not the capture.
		args = append(args, "-DateTimeOriginal="+d, "-CreateDate="+d)
	}
	if f.Rating != nil {
		// Group-less on purpose: exiftool updates every group already
		// holding Rating and creates it in the preferred group (XMP)
		// otherwise. That keeps a pre-existing EXIF rating from shadowing
		// a freshly written XMP one when photometa reads it back.
		val := ""
		if *f.Rating > 0 {
			val = strconv.Itoa(*f.Rating)
		}
		args = append(args, "-Rating="+val)
	}
	if f.GPS != nil {
		gps, err := gpsAssignments(*f.GPS)
		if err != nil {
			return nil, err
		}
		args = append(args, gps...)
	}
	if f.Keywords != nil {
		// MWG:Keywords writes IPTC:Keywords and XMP-dc:Subject together and
		// keeps them synced — the same composite photometa reads back, and
		// the one that works for XMP-only formats (PNG screenshots, HEIC).
		// A list tag replaces by clearing first (empty assignment) then
		// adding each value; an empty list therefore just clears the tag.
		args = append(args, "-MWG:Keywords=")
		for _, kw := range *f.Keywords {
			args = append(args, "-MWG:Keywords="+kw)
		}
	}
	return args, nil
}

// exifDateLayout is the EXIF wire format photometa.normalizeDate converts
// away from when reading; writes have to convert back to it.
const exifDateLayout = "2006:01:02 15:04:05"

// inputDateLayouts are the shapes accepted from the API, in priority
// order. The first is what the dashboard round-trips (photometa's
// normalized output); the colon forms accept a raw EXIF value pasted in.
// Unlike video's ©day atom, EXIF has no bare-year form, so "2021" is
// rejected rather than silently stored as something else.
var inputDateLayouts = []string{
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04",
	"2006-01-02",
	"2006:01:02 15:04:05",
	"2006:01:02",
}

// subsecOffsetDate matches a date-time with seconds followed by fractional
// seconds, a UTC offset, or both ("2026-04-20 13:21:48.949-07:00"); group 1 is
// the part EXIF can store.
var subsecOffsetDate = regexp.MustCompile(
	`^(\d{4}[-:]\d{2}[-:]\d{2}[ T]\d{2}:\d{2}:\d{2})(?:[.,]\d+)?(?:Z|[+-]\d{2}(?::?\d{2})?)?$`)

// toEXIFDate converts an API date string to the EXIF "YYYY:MM:DD HH:MM:SS"
// form. An empty string passes through as empty (clearing the tag). A
// date-only value is anchored at midnight.
func toEXIFDate(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	// A photo can show a date with fractional seconds and a UTC offset (the
	// dashboard displays the stored string as it is), but EXIF's date-time has
	// room for neither: exiftool keeps the wall-clock part and discards the
	// rest without a word (checked with 13.55). So accept them and write the
	// wall-clock part, rather than rejecting what the dashboard itself showed.
	if m := subsecOffsetDate.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	for _, layout := range inputDateLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format(exifDateLayout), nil
		}
	}
	return "", fmt.Errorf("invalid date %q: expected YYYY-MM-DD or YYYY-MM-DD HH:MM:SS", s)
}

// gpsAssignments builds the exiftool arguments for a capture location.
//
// Four tags, not two. EXIF stores a coordinate as an unsigned magnitude plus
// a hemisphere reference, so writing GPSLatitude alone leaves the sign to
// whatever GPSLatitudeRef the file already carried — which for a file that
// never had coordinates is nothing, and for one being corrected is the old
// hemisphere. Writing the magnitude with an explicit ref is unambiguous in
// both cases, and photometa reads the pair back signed (it extracts with -n).
//
// Everything else in the file that says where it was taken, or describes that
// place, goes in both cases (TC-0255): a photo editor's XMP copy of the
// coordinate has no reference tags, so a magnitude written there lands in the
// wrong hemisphere, and the altitude and accuracy are those of the old place.
// City and country names are not touched; nobody asked for those to change.
func gpsAssignments(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return append([]string{
			"-GPSLatitude=", "-GPSLatitudeRef=",
			"-GPSLongitude=", "-GPSLongitudeRef=",
		}, oldPhotoPlace...), nil
	}
	lat, lon, err := geo.ParseCoordinates(value)
	if err != nil {
		return nil, err
	}
	latRef, lonRef := "N", "E"
	if lat < 0 {
		latRef = "S"
	}
	if lon < 0 {
		lonRef = "W"
	}
	return append([]string{
		"-EXIF:GPSLatitude=" + formatDegrees(math.Abs(lat)), "-EXIF:GPSLatitudeRef=" + latRef,
		"-EXIF:GPSLongitude=" + formatDegrees(math.Abs(lon)), "-EXIF:GPSLongitudeRef=" + lonRef,
		"-XMP-exif:GPSLatitude=", "-XMP-exif:GPSLongitude=",
	}, oldPhotoPlace...), nil
}

// oldPhotoPlace removes what else a photo says about where it was taken, from
// EXIF and XMP alike.
var oldPhotoPlace = []string{
	"-GPSAltitude=", "-GPSAltitudeRef=", "-GPSHPositioningError=",
	"-GPSAreaInformation=", "-GPSProcessingMethod=",
	"-GPSDestLatitude=", "-GPSDestLatitudeRef=", "-GPSDestLongitude=", "-GPSDestLongitudeRef=",
	"-GPSDestBearing=", "-GPSDestBearingRef=", "-GPSDestDistance=", "-GPSDestDistanceRef=",
}

// oldVideoPlace removes what else a video says about where it was taken: the
// 'loci' atom ffmpeg writes, which ffprobe reads as the location, the iTunes
// and XMP copies, and the accuracy and place name phones add.
var oldVideoPlace = []string{
	"-UserData:LocationInformation=", "-ItemList:GPSCoordinates=", "-XMP-exif:GPS*=", "-Keys:Location*=",
}

// videoLocationAssignments builds the exiftool arguments that write a capture
// location into an MP4/QuickTime container. An empty value clears it, matching
// every other field here.
//
// ⚠️ This is not the EXIF pair the photo path writes. A video's location lives
// in the QuickTime 'Keys' atom (what an iPhone writes) and the MP4 udta '©xyz'
// atom (what ffmpeg calls `location`), so both are set — writing only one
// leaves a file whose location depends on which reader looks. exiftool renders
// them as the ISO 6709 string scan.extractAV already reads back through
// geo.ParseISO6709, which is what makes the write round-trip.
//
// Every other copy of the place is removed (oldVideoPlace, TC-0255), or a
// cleared location would still be there for the next scan to read. A GPS track
// recorded alongside the picture, as action cameras do, is not touched.
//
// The value is signed and space-separated rather than carrying N/S/E/W
// hemisphere refs: QuickTime has no ref fields, the sign is the hemisphere.
func videoLocationAssignments(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return append([]string{"-Keys:GPSCoordinates=", "-UserData:GPSCoordinates="}, oldVideoPlace...), nil
	}
	lat, lon, err := geo.ParseCoordinates(value)
	if err != nil {
		return nil, err
	}
	v := formatDegrees(lat) + " " + formatDegrees(lon)
	return append([]string{"-Keys:GPSCoordinates=" + v, "-UserData:GPSCoordinates=" + v}, oldVideoPlace...), nil
}

// ValidateLocation reports whether a location can be written to a video,
// without touching any file, so a malformed coordinate is a 400 rather than a
// write failure. It is the video mirror of Fields.Validate.
func ValidateLocation(value string) error {
	_, err := videoLocationAssignments(value)
	return err
}

// mp4Exts are the videos that can hold a location.
var mp4Exts = map[string]bool{".mp4": true, ".m4v": true, ".mov": true}

// WriteLocation writes a capture location into a video file.
//
// ⚠️ This is the one thing in this package that is not about photos, and it
// lives here because the *tool* is what decides: exiftool writes QuickTime
// location atoms and kid3/TagLib cannot reach them, so a video geotag is an
// exiftool write however it is packaged. Everything it needs — the coordinate
// parser, the error attribution, the vanished-file check — is already here.
//
// ⚠️ It was long recorded that this required an ffmpeg remux of the whole
// file. It does not: measured 2026-08-27, exiftool does it in 2.27 s on a
// 0.94 GB MP4, against 5.6 s for the remux it supposedly required. It is the
// same cost class as a photo write, which also copies the whole file via
// -overwrite_original.
//
// It is still O(file size) — the whole file is copied — but the constant is
// smaller than the external-drive case was feared to be: the same 0.94 GB
// file takes 3.38 s on an exFAT external NVMe, ~285 MB/s against the local
// SSD's ~415 MB/s. A much slower exFAT figure (~20 MB/s) measured on earlier
// hardware is not what this path costs on the drives now in use.
//
// A container that cannot hold the atoms (AVI, MKV) fails here with exiftool's
// own message — "Can't currently write RIFF AVI files" — which is accurate and
// actionable, so it is surfaced rather than pre-empted by an extension list
// that would drift from what exiftool actually supports.
func WriteLocation(path, value string) error {
	args, err := videoLocationAssignments(value)
	if err != nil {
		return err
	}
	// ffmpeg's own key for a location is one exiftool cannot write. Normalizing
	// turns it into Apple's, which this replaces.
	if mp4Exts[strings.ToLower(filepath.Ext(path))] {
		if _, err := tagnormalize.Normalize(path); err != nil {
			return fmt.Errorf("the location was not changed: %w", err)
		}
	}
	// QuickTimeHandler=1 makes exiftool create the 'mdta' handler a Keys atom
	// needs when the file has none yet — without it a file that never carried
	// a location silently gains no Keys tag.
	args = append([]string{"-api", "QuickTimeHandler=1"}, args...)
	if msg := run(append(args, path)); msg != "" {
		return fmt.Errorf("%s%s", attributeTo(msg, path), unreadableSuffix(path))
	}
	return nil
}

// attributeTo reduces an exiftool message to the part about this one path,
// so the reason is not crowded out by a path the caller already knows.
func attributeTo(msg, path string) string {
	if attributed, leftover := parseErrors(msg, []string{path}); attributed[path] != "" {
		return attributed[path]
	} else if leftover != "" {
		return leftover
	}
	return msg
}

// formatDegrees renders a magnitude for exiftool.
//
// 'f' rather than 'g', because 'g' switches to an exponent for a coordinate
// close to the equator or the prime meridian ("1.7403e-05"), which exiftool
// does not parse. A precision of -1 asks for the shortest decimal that reads
// back as the same float64, so the value written is exactly the value parsed
// and nothing is rounded away on the way to the file.
func formatDegrees(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// Write applies the edits in f to a single photo. It is a no-op (nil
// error) when f requests no changes.
//
// There is no read-back verification here, unlike tagwrite.Write: kid3-cli
// can exit 0 having silently written nothing, whereas exiftool reports its
// failures. The single-file server path also re-extracts the file via
// scan.RefreshFile immediately afterwards and returns that record, so the
// round-trip is verified by construction.
func Write(path string, f Fields) error {
	if f.Empty() {
		return nil
	}
	args, err := f.assignments()
	if err != nil {
		return err
	}
	if msg := run(append(args, path)); msg != "" {
		// Attribute the message to this one path, so the error reads
		// "Format error in file" rather than repeating a path the caller
		// already knows — long paths otherwise crowd out the actual reason
		// in a toast, which is where this is usually read.
		return fmt.Errorf("%s%s", attributeTo(msg, path), unreadableSuffix(path))
	}
	return nil
}

// unreadableSuffix names the other thing a write failure can mean.
//
// ⚠️ exiftool reports a file it cannot read as "Format error in file", which
// reads like a malformed photo — and is indistinguishable from a photo that
// was perfectly fine until its disk went away mid-write. That is not a
// hypothetical: it happened on the first real use of this feature, on an
// external NVMe that disconnected during a save, and the message sent the
// investigation at the file instead of at the drive.
//
// So the file is stat'ed after a failure. The two cases want completely
// different responses — re-seat the drive, or leave that photo alone — and
// only the message can tell them apart.
func unreadableSuffix(path string) string {
	if _, err := os.Stat(path); err != nil {
		return " (the file could not be read afterwards, so this may be the storage" +
			" going away rather than a problem with the file: " + err.Error() + ")"
	}
	return ""
}

// WriteBatch applies the same edits to many photos, chunking them into as
// few exiftool invocations as possible. Bulk edits write identical values
// to every file, so one process can cover a whole chunk — worth doing
// because exiftool's startup is ~150ms, which per-file would dominate a
// several-hundred-photo rating pass.
//
// It returns a path -> reason map of the files that failed; a nil map (and
// nil error) means every path succeeded. The error is non-nil only for a
// problem with f itself, where nothing was attempted.
func WriteBatch(paths []string, f Fields) (map[string]string, error) {
	if f.Empty() || len(paths) == 0 {
		return nil, nil
	}
	args, err := f.assignments()
	if err != nil {
		return nil, err
	}
	failed := make(map[string]string)
	for start := 0; start < len(paths); start += batchSize {
		end := min(start+batchSize, len(paths))
		chunk := paths[start:end]

		msg := run(append(append([]string(nil), args...), chunk...))
		if msg == "" {
			continue
		}
		attributed, unattributed := parseErrors(msg, chunk)
		for p, reason := range attributed {
			failed[p] = reason
		}
		if unattributed == "" {
			continue
		}
		// Something went wrong that could not be pinned to a specific
		// file (e.g. exiftool itself failed to start). Re-run the
		// unattributed files one at a time so each failure is reported
		// against the path it belongs to rather than smearing one vague
		// reason across the whole chunk.
		for _, p := range chunk {
			if _, done := attributed[p]; done {
				continue
			}
			if err := Write(p, f); err != nil {
				failed[p] = err.Error()
			}
		}
	}
	if len(failed) == 0 {
		return nil, nil
	}
	return failed, nil
}

// run executes exiftool with the given assignment + path arguments and
// returns its trimmed output, which is empty on success.
//
//   - -q silences the "N image files updated" chatter but still prints
//     "Error:" lines, so any remaining output means a real failure.
//   - -m ignores minor errors, so a photo with a slightly malformed EXIF
//     block can still be rated instead of being permanently unwritable.
//   - -overwrite_original writes a temp file in the same directory and
//     renames over the original. Note this needs the *directory* to be
//     writable, not the file — which is exactly what the server's
//     access(2) W_OK probe checks. It does preserve the original's
//     permission bits.
//   - mtime is deliberately left to advance rather than preserved with -P.
//     A frozen mtime is invisible to backup/sync tools that key their
//     change detection off it (rsync's default quick-check is size+mtime),
//     so a metadata-only edit that doesn't resize the file would otherwise
//     never reach a backup. Nothing internal depends on mtime advancing
//     either way: the server re-extracts the file and rewrites its record
//     in the same request (scan.RefreshFile), and the scanner detects
//     *external* changes by (mtime, size) plus `tidecomb scan --verify`. See
//     internal/fsattr, which does the same for the non-exiftool paths.
func run(args []string) string {
	full := append([]string{"-q", "-m", "-overwrite_original"}, args...)
	out, err := exec.Command("exiftool", full...).CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if err != nil && msg == "" {
		return err.Error()
	}
	return msg
}

// parseErrors splits exiftool's output into per-path failure reasons plus
// whatever could not be attributed to one of the given paths.
//
// Each failure prints as "Error: <message> - <path>". The message is
// free-form and real paths routinely contain " - " (e.g. a "03 - Example Trip"
// album directory), so splitting on that separator is ambiguous. Instead
// each line is matched against the paths actually passed to this
// invocation, longest first so a path that is a suffix of another cannot
// steal the match.
//
// Lines that are not errors (exiftool's "Warning:" output is advisory and
// does not mean the write failed) are ignored.
func parseErrors(out string, paths []string) (map[string]string, string) {
	attributed := make(map[string]string)
	var leftover []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		rest, isErr := strings.CutPrefix(line, "Error: ")
		if !isErr {
			continue
		}
		best := ""
		for _, p := range paths {
			if strings.HasSuffix(rest, " - "+p) && len(p) > len(best) {
				best = p
			}
		}
		if best == "" {
			leftover = append(leftover, line)
			continue
		}
		attributed[best] = strings.TrimSuffix(rest, " - "+best)
	}
	return attributed, strings.Join(leftover, "; ")
}
