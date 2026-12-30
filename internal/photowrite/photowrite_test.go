package photowrite

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/photometa"
)

func s(v string) *string { return &v }
func i(v int) *int       { return &v }

func TestToEXIFDate(t *testing.T) {
	ok := []struct{ in, want string }{
		{"", ""}, // clears the tag
		{"2021-03-04 05:06:07", "2021:03:04 05:06:07"},
		{"2021-03-04T05:06:07", "2021:03:04 05:06:07"},
		{"2021-03-04 05:06", "2021:03:04 05:06:00"},
		{"2021-03-04", "2021:03:04 00:00:00"},
		{"  2021-03-04  ", "2021:03:04 00:00:00"},
		{"2021:03:04 05:06:07", "2021:03:04 05:06:07"}, // raw EXIF passes through
		// What the dashboard shows for a photo whose stored date has a
		// fraction and an offset: EXIF holds neither, so the wall clock is kept.
		{"2026-04-20 13:21:48.949-07:00", "2026:04:20 13:21:48"},
		{"2026-04-20T13:21:48.5Z", "2026:04:20 13:21:48"},
		{"2026-04-20 13:21:48+0530", "2026:04:20 13:21:48"},
		{"2026-04-20 13:21:48,25", "2026:04:20 13:21:48"},
	}
	for _, c := range ok {
		got, err := toEXIFDate(c.in)
		if err != nil {
			t.Errorf("toEXIFDate(%q): unexpected error %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("toEXIFDate(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// EXIF has no bare-year form (unlike video's ©day atom), so these are
	// rejected rather than silently stored as something else.
	for _, bad := range []string{
		"2021", "March 2021", "04/03/2021", "2021-13-01",
		// A zone or fraction on a value with no seconds is not a shape we know.
		"2021-03-04 05:06-07:00", "2021-03-04-07:00",
	} {
		if _, err := toEXIFDate(bad); err == nil {
			t.Errorf("toEXIFDate(%q): want error, got nil", bad)
		}
	}
}

func TestAssignments(t *testing.T) {
	args, err := Fields{
		Title:   s("T"),
		Comment: s("C"),
		Date:    s("2021-03-04"),
		Rating:  i(4),
	}.assignments()
	if err != nil {
		t.Fatalf("assignments: %v", err)
	}
	want := []string{
		"-Title=T",
		// Both groups: photometa prefers EXIF ImageDescription, so writing
		// XMP alone would be shadowed by a pre-existing EXIF value.
		"-EXIF:ImageDescription=C",
		"-XMP-dc:Description=C",
		"-DateTimeOriginal=2021:03:04 00:00:00",
		"-CreateDate=2021:03:04 00:00:00",
		"-Rating=4", // group-less, so an existing EXIF rating is updated too
	}
	if !slices.Equal(args, want) {
		t.Errorf("assignments:\n got %q\nwant %q", args, want)
	}

	// An empty value deletes the tag; rating 0 clears it.
	args, err = Fields{Title: s(""), Rating: i(0)}.assignments()
	if err != nil {
		t.Fatalf("assignments (clear): %v", err)
	}
	if !slices.Equal(args, []string{"-Title=", "-Rating="}) {
		t.Errorf("clearing: got %q", args)
	}

	// An unset field is never written, and a bad date is reported without
	// touching any file.
	if args, _ := (Fields{}).assignments(); len(args) != 0 {
		t.Errorf("empty Fields: got %q", args)
	}
	if err := (Fields{Date: s("2021")}).Validate(); err == nil {
		t.Error("Validate with a bare year: want error, got nil")
	}
}

// TestParseErrors covers the attribution rule that matters in practice:
// exiftool prints "Error: <message> - <path>", and real library paths
// contain " - " (e.g. a "03 - Example Trip" album directory), so the path
// cannot be recovered by splitting on that separator.
func TestParseErrors(t *testing.T) {
	paths := []string{
		"/m/03 - Example Trip/a - b.jpg",
		"/m/ok.jpg",
		"/m/b.jpg",
	}
	out := "Error: Not a valid JPG (looks more like a TXT) - /m/03 - Example Trip/a - b.jpg\n" +
		"Warning: [minor] something advisory - /m/ok.jpg\n" +
		"Error: File not found - /m/b.jpg"

	got, leftover := parseErrors(out, paths)
	if leftover != "" {
		t.Errorf("leftover: got %q, want empty", leftover)
	}
	if len(got) != 2 {
		t.Fatalf("got %d attributed errors, want 2: %v", len(got), got)
	}
	if msg := got["/m/03 - Example Trip/a - b.jpg"]; msg != "Not a valid JPG (looks more like a TXT)" {
		t.Errorf("path containing \" - \": got %q", msg)
	}
	if msg := got["/m/b.jpg"]; msg != "File not found" {
		t.Errorf("second error: got %q", msg)
	}
	// A Warning line is advisory and must not be reported as a failure.
	if _, bad := got["/m/ok.jpg"]; bad {
		t.Error("a Warning line was treated as a failure")
	}

	// An error naming a path outside this invocation cannot be attributed.
	_, leftover = parseErrors("Error: something broke - /elsewhere.jpg", paths)
	if leftover == "" {
		t.Error("unattributable error: want leftover, got empty")
	}
}

// synthPhoto writes a small valid image of the given extension via ffmpeg.
func synthPhoto(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	gen := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", path)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth %s failed: %v: %s", name, err, out)
	}
	return path
}

// readBack extracts the file the same way the scanner does.
func readBack(t *testing.T, path string) photometa.Meta {
	t.Helper()
	metas, err := photometa.Extract([]string{path})
	if err != nil {
		t.Fatalf("photometa.Extract: %v", err)
	}
	if len(metas) != 1 {
		t.Fatalf("photometa.Extract: got %d results, want 1", len(metas))
	}
	return metas[0]
}

// TestWriteRoundTrip writes every editable field and confirms
// internal/photometa reads back the exact values — the same guarantee
// tagwrite's round-trip test gives for MP4 ilst atoms. Each file is
// pre-seeded with EXIF-only Rating and ImageDescription, which is the case
// that silently breaks if the writer only touches XMP: photometa prefers
// the EXIF group, so a stale value there would shadow the edit.
func TestWriteRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("exiftool not installed")
	}
	dir := t.TempDir()

	for _, name := range []string{"p.jpg", "p.png"} {
		t.Run(name, func(t *testing.T) {
			path := synthPhoto(t, dir, name)
			seed := exec.Command("exiftool", "-q", "-overwrite_original",
				"-EXIF:ImageDescription=stale exif desc", "-EXIF:Rating=2", path)
			if out, err := seed.CombinedOutput(); err != nil {
				t.Fatalf("seeding EXIF tags: %v: %s", err, out)
			}

			if err := Write(path, Fields{
				Title:    s("Sunset at the pier"),
				Comment:  s("edited via mm"),
				Date:     s("2021-03-04 05:06:07"),
				Rating:   i(4),
				Keywords: &[]string{"game", "screenshot"},
			}); err != nil {
				t.Fatalf("Write: %v", err)
			}

			m := readBack(t, path)
			checks := []struct{ field, got, want string }{
				{"title", m.Title, "Sunset at the pier"},
				{"comment", m.Description, "edited via mm"},
				{"date", m.Date, "2021-03-04 05:06:07"},
			}
			for _, c := range checks {
				if c.got != c.want {
					t.Errorf("%s: want %q, got %q", c.field, c.want, c.got)
				}
			}
			if m.Rating == nil || *m.Rating != 4 {
				t.Errorf("rating: want 4, got %v", m.Rating)
			}
			// Keywords round-trip through MWG (XMP-dc:Subject for png/jpg),
			// which is exactly what photometa reads back.
			if len(m.Keywords) != 2 || m.Keywords[0] != "game" || m.Keywords[1] != "screenshot" {
				t.Errorf("keywords: want [game screenshot], got %v", m.Keywords)
			}

			// Clearing: an empty value removes the tag, rating 0 unrates, an
			// empty keyword list removes the keywords.
			if err := Write(path, Fields{
				Title:    s(""),
				Comment:  s(""),
				Rating:   i(0),
				Keywords: &[]string{},
			}); err != nil {
				t.Fatalf("Write (clear): %v", err)
			}
			m = readBack(t, path)
			if m.Title != "" || m.Description != "" || m.Rating != nil || len(m.Keywords) != 0 {
				t.Errorf("after clear: title=%q comment=%q rating=%v keywords=%v", m.Title, m.Description, m.Rating, m.Keywords)
			}
			// The date was not part of the clearing patch, so it must be
			// untouched — a write only ever affects the fields it names.
			if m.Date != "2021-03-04 05:06:07" {
				t.Errorf("unrequested field changed: date=%q", m.Date)
			}
		})
	}
}

// TestWriteRoundTripHEIC covers the format most at risk of a write
// corrupting the file. The picture is synthesized, so it has one image item,
// not the tiles of a camera's file.
func TestWriteRoundTripHEIC(t *testing.T) {
	if !Available() {
		t.Skip("exiftool not installed")
	}
	src := filepath.Join(t.TempDir(), "src.jpg")
	card(t, src)
	command(t, "exiftool", "-q", "-overwrite_original", "-DateTimeOriginal=2026:01:15 18:30:00", src)
	path := filepath.Join(t.TempDir(), "p.heic")
	heicOf(t, src, path)
	if readBack(t, path).Date == "" {
		t.Fatal("the synthetic HEIC has no capture date to keep")
	}

	if err := Write(path, Fields{Title: s("Coast"), Rating: i(3)}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	m := readBack(t, path)
	if m.Title != "Coast" {
		t.Errorf("title: want %q, got %q", "Coast", m.Title)
	}
	if m.Rating == nil || *m.Rating != 3 {
		t.Errorf("rating: want 3, got %v", m.Rating)
	}
	// The capture date came from the camera and was not edited; it must
	// survive, proving the write did not discard existing metadata.
	if m.Date == "" {
		t.Error("existing capture date was lost by the write")
	}
	// The image data must still decode after the metadata write.
	if _, err := exec.LookPath("heif-thumbnailer"); err == nil {
		if out, err := exec.Command("heif-thumbnailer", path, os.DevNull).CombinedOutput(); err != nil {
			t.Errorf("HEIC no longer decodable after write: %v: %s", err, out)
		}
	}
}

// TestWriteBatch checks that one invocation covers many files and that a
// single bad file is reported against its own path without preventing the
// others from being written.
func TestWriteBatch(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("exiftool not installed")
	}
	dir := t.TempDir()
	good1 := synthPhoto(t, dir, "a.jpg")
	good2 := synthPhoto(t, dir, "b.jpg")
	bad := filepath.Join(dir, "bad.jpg")
	if err := os.WriteFile(bad, []byte("not an image"), 0o644); err != nil {
		t.Fatal(err)
	}

	failed, err := WriteBatch([]string{good1, bad, good2}, Fields{Rating: i(5)})
	if err != nil {
		t.Fatalf("WriteBatch: %v", err)
	}
	if len(failed) != 1 {
		t.Fatalf("want exactly 1 failure, got %d: %v", len(failed), failed)
	}
	if _, ok := failed[bad]; !ok {
		t.Errorf("failure attributed to the wrong path: %v", failed)
	}
	for _, p := range []string{good1, good2} {
		if m := readBack(t, p); m.Rating == nil || *m.Rating != 5 {
			t.Errorf("%s: rating not written alongside a failing file: %v", filepath.Base(p), m.Rating)
		}
	}

	// No requested changes means no exec and no failures.
	if failed, err := WriteBatch([]string{good1}, Fields{}); err != nil || failed != nil {
		t.Errorf("empty Fields: got failed=%v err=%v", failed, err)
	}
}

// TestWritePreservesMode confirms an edit changes the file's bytes without
// disturbing its permissions, and deliberately lets mtime advance. A frozen
// mtime is invisible to a backup/sync tool keying change detection off it
// (rsync's default quick-check is size+mtime), so a metadata-only edit that
// doesn't resize the file must still move mtime forward. Nothing internal
// relies on mtime advancing either way: the caller re-extracts and rewrites
// the record in the same request (scan.RefreshFile).
func TestWritePreservesMode(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("exiftool not installed")
	}
	dir := t.TempDir()
	path := synthPhoto(t, dir, "p.jpg")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	// Backdated so an advanced mtime is unmistakable.
	before := time.Unix(1_600_000_000, 0)
	if err := os.Chtimes(path, before, before); err != nil {
		t.Fatal(err)
	}

	if err := Write(path, Fields{Rating: i(4), Title: s("Sunset")}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().After(before) {
		t.Errorf("mtime = %v, want it advanced past %v (no -P)", st.ModTime(), before)
	}
	if st.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", st.Mode().Perm())
	}
	// The edit itself must still have landed.
	if m := readBack(t, path); m.Rating == nil || *m.Rating != 4 || m.Title != "Sunset" {
		t.Errorf("edit did not land: rating=%v title=%q", m.Rating, m.Title)
	}
}

// TestWriteBatchAdvancesMtime covers the bulk path, which passes the same
// flags but many paths per invocation.
func TestWriteBatchAdvancesMtime(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("exiftool not installed")
	}
	dir := t.TempDir()
	before := time.Unix(1_600_000_000, 0)
	var paths []string
	for _, name := range []string{"a.jpg", "b.jpg", "c.jpg"} {
		p := synthPhoto(t, dir, name)
		if err := os.Chtimes(p, before, before); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}

	failed, err := WriteBatch(paths, Fields{Rating: i(5)})
	if err != nil || len(failed) != 0 {
		t.Fatalf("WriteBatch: %v failed=%v", err, failed)
	}
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !st.ModTime().After(before) {
			t.Errorf("%s: mtime = %v, want it advanced past %v", filepath.Base(p), st.ModTime(), before)
		}
	}
}

// TestGPSAssignments covers the argument shape rather than the round trip:
// four tags first in each write, magnitudes unsigned, hemisphere carried by the
// refs. TestLocationLeavesNoOldPlace covers the rest.
func TestGPSAssignments(t *testing.T) {
	cases := []struct {
		name, in string
		want     []string
	}{
		{"north east", "41.40338, 2.17403", []string{
			"-EXIF:GPSLatitude=41.40338", "-EXIF:GPSLatitudeRef=N",
			"-EXIF:GPSLongitude=2.17403", "-EXIF:GPSLongitudeRef=E",
		}},
		// The southern/western case is the one that goes wrong silently: the
		// magnitude must lose its sign and the ref must gain it.
		{"south west", "-33.8688, -151.2093", []string{
			"-EXIF:GPSLatitude=33.8688", "-EXIF:GPSLatitudeRef=S",
			"-EXIF:GPSLongitude=151.2093", "-EXIF:GPSLongitudeRef=W",
		}},
		{"hemisphere letters", "33.8688 S, 151.2093 W", []string{
			"-EXIF:GPSLatitude=33.8688", "-EXIF:GPSLatitudeRef=S",
			"-EXIF:GPSLongitude=151.2093", "-EXIF:GPSLongitudeRef=W",
		}},
		// Near the prime meridian, a %g would render an exponent exiftool
		// cannot parse.
		{"tiny magnitude", "0.0000217403, 0.0000174031", []string{
			"-EXIF:GPSLatitude=0.0000217403", "-EXIF:GPSLatitudeRef=N",
			"-EXIF:GPSLongitude=0.0000174031", "-EXIF:GPSLongitudeRef=E",
		}},
		// Clearing removes the refs too, so no orphaned hemisphere is left
		// to be applied to a coordinate written later.
		{"clear", "", []string{
			"-GPSLatitude=", "-GPSLatitudeRef=",
			"-GPSLongitude=", "-GPSLongitudeRef=",
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Fields{GPS: s(c.in)}.assignments()
			if err != nil {
				t.Fatalf("assignments: %v", err)
			}
			if len(got) < len(c.want) || !slices.Equal(got[:len(c.want)], c.want) {
				t.Errorf("assignments:\n got %q\nwant %q", got, c.want)
			}
		})
	}

	// A bad coordinate is reported by Validate without touching any file,
	// so a bulk edit rejects the request rather than failing per file.
	for _, bad := range []string{"41.40338", "91, 0", `41°24'N 2°10'E`, "here"} {
		if err := (Fields{GPS: s(bad)}).Validate(); err == nil {
			t.Errorf("Validate(%q): want error, got nil", bad)
		}
	}
}

// TestWriteRoundTripGPS is the guarantee the whole geo-fill feature rests
// on: a coordinate written into a file is the coordinate internal/photometa
// reads back out of it, so the database (which is derived from that read)
// cannot disagree with the file.
//
// .cr2 is covered deliberately. Files that never captured a location are
// disproportionately camera RAW, so excluding RAW would exclude the feature's
// own motivating case — and internal/scan's comment claiming RAW is "not
// editable in place" was never enforced on the write path (nothing consults
// IsRawPhoto there), so this is the test that says which way it actually is.
func TestWriteRoundTripGPS(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("exiftool not installed")
	}
	dir := t.TempDir()

	// Both hemispheres, because a lost sign is the failure that still looks
	// like a working feature.
	for _, c := range []struct {
		file, write string
		lat, lon    float64
	}{
		{"n.jpg", "41.40338, 2.17403", 41.40338, 2.17403},
		{"s.jpg", "-33.8688, -151.2093", -33.8688, -151.2093},
		{"n.png", "41.40338, 2.17403", 41.40338, 2.17403},
		{"s.cr2", "-33.8688, -151.2093", -33.8688, -151.2093},
	} {
		t.Run(c.file, func(t *testing.T) {
			// A .cr2 is a TIFF variant, and exiftool identifies the file
			// written here as CR2, so this exercises the real RAW path.
			name := c.file
			if filepath.Ext(name) == ".cr2" {
				name = "raw.tiff"
			}
			path := synthPhoto(t, dir, name)
			if name != c.file {
				renamed := filepath.Join(dir, c.file)
				if err := os.Rename(path, renamed); err != nil {
					t.Fatal(err)
				}
				path = renamed
			}

			if err := Write(path, Fields{GPS: s(c.write)}); err != nil {
				t.Fatalf("Write: %v", err)
			}
			m := readBack(t, path)
			if m.GPSLat == nil || m.GPSLon == nil {
				t.Fatalf("coordinates not read back: lat=%v lon=%v", m.GPSLat, m.GPSLon)
			}
			if !closeEnough(*m.GPSLat, c.lat) || !closeEnough(*m.GPSLon, c.lon) {
				t.Errorf("round trip: wrote %q, read back (%v, %v), want (%v, %v)",
					c.write, *m.GPSLat, *m.GPSLon, c.lat, c.lon)
			}

			// Clearing puts the file back to having no location at all,
			// which is what makes an edit reversible and what missing=gps
			// then reports on.
			if err := Write(path, Fields{GPS: s("")}); err != nil {
				t.Fatalf("Write (clear): %v", err)
			}
			if m = readBack(t, path); m.GPSLat != nil || m.GPSLon != nil {
				t.Errorf("after clear: lat=%v lon=%v, want both nil", m.GPSLat, m.GPSLon)
			}
		})
	}
}

// closeEnough compares coordinates at about a millimetre. EXIF stores them as
// rationals, so an exact float comparison would be testing the encoding
// rather than the round trip.
func closeEnough(a, b float64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d < 1e-7
}

// TestWriteErrorNamesTheReasonNotThePath covers what a failure actually reads
// like, which is where this landed in the field: the message is shown in a
// toast, and a long library path pushed the reason out of view entirely.
func TestWriteErrorNamesTheReasonNotThePath(t *testing.T) {
	if !Available() {
		t.Skip("exiftool not installed")
	}
	// A file that is not a photo at all: exiftool refuses it, and the path
	// is one this test knows so the attribution can be checked exactly.
	dir := t.TempDir()
	path := filepath.Join(dir, "07 - not a photo - really.jpg")
	if err := os.WriteFile(path, []byte("this is not a JPEG"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Write(path, Fields{GPS: s("41.40338, 2.17403")})
	if err == nil {
		t.Fatal("want an error writing to a non-photo")
	}
	// The path contains " - " twice, which is exactly why parseErrors matches
	// on the known path rather than splitting on that separator.
	if strings.Contains(err.Error(), path) {
		t.Errorf("the path should be stripped, the caller already knows it: %v", err)
	}
	if strings.TrimSpace(err.Error()) == "" {
		t.Error("the reason was stripped along with the path")
	}
}

// A write failure against a file that has since vanished must say so. It is
// the same exiftool message ("Format error in file") either way, and the two
// want opposite responses — check the drive, or leave that photo alone.
func TestWriteErrorDistinguishesStorageGoingAway(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone.jpg")
	got := unreadableSuffix(missing)
	if got == "" {
		t.Fatal("a missing file should add the storage caveat")
	}
	if !strings.Contains(got, "storage") {
		t.Errorf("the caveat should name the possibility plainly: %q", got)
	}
	// A file that is present adds nothing, so an ordinary bad-photo error
	// stays short.
	present := filepath.Join(t.TempDir(), "here.jpg")
	if err := os.WriteFile(present, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if suffix := unreadableSuffix(present); suffix != "" {
		t.Errorf("a readable file should add nothing, got %q", suffix)
	}
}
