package photometa

import (
	"strings"
	"testing"
)

const sample = `[{
  "SourceFile": "/media/pictures/2001/03 - Example Trip/IMG_0001.HEIC",
  "DateTimeOriginal": "2001:02:03 04:05:06",
  "Model": "iPhone 17 Pro",
  "ImageWidth": 5712,
  "ImageHeight": 4284,
  "GPSLatitude": 12.3456,
  "GPSLongitude": -65.4321,
  "GPSAltitude": 100.5,
  "GPSAltitudeRef": 1,
  "GPSImgDirection": 123.4,
  "GPSHPositioningError": 2.2,
  "LocationCreatedCity": "Exampleville",
  "City": "ignored-lower-priority",
  "LocationCreatedProvinceState": "Example State",
  "Country-PrimaryLocationName": "United States",
  "LocationCreatedCountryCode": "US",
  "Sub-location": "Example Landing",
  "Keywords": ["Landscape","Mountains"]
},{
  "SourceFile": "/media/pictures/2002/IMG_0002.jpeg",
  "DateTimeOriginal": "2002:03:04 05:06:07",
  "Rating": 4,
  "Title": "Sunset",
  "ImageDescription": "Golden hour",
  "Model": "iPhone 17 Pro",
  "ImageWidth": 4032,
  "ImageHeight": 3024,
  "City": "Sampleton",
  "Province-State": "EX",
  "Country-PrimaryLocationName": "USA",
  "Keywords": "Sunset"
},{
  "SourceFile": "/media/pictures/bare.jpg"
}]`

func TestParse(t *testing.T) {
	metas, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if len(metas) != 3 {
		t.Fatalf("got %d entries", len(metas))
	}

	heic := metas[0]
	if heic.Date != "2001-02-03 04:05:06" {
		t.Errorf("date normalization: %q", heic.Date)
	}
	if heic.Camera != "iPhone 17 Pro" || heic.Width != 5712 || heic.Height != 4284 {
		t.Errorf("heic fields: %+v", heic)
	}
	if heic.GPSLat == nil || *heic.GPSLat != 12.3456 || heic.GPSLon == nil || *heic.GPSLon != -65.4321 {
		t.Errorf("gps: %+v", heic)
	}
	// GPSAltitudeRef 1 = below sea level, so the magnitude is negated.
	if heic.Altitude == nil || *heic.Altitude != -100.5 {
		t.Errorf("altitude: %+v", heic.Altitude)
	}
	if heic.Direction == nil || *heic.Direction != 123.4 {
		t.Errorf("direction: %+v", heic.Direction)
	}
	if heic.Accuracy == nil || *heic.Accuracy != 2.2 {
		t.Errorf("accuracy: %+v", heic.Accuracy)
	}
	if heic.Rating != nil {
		t.Errorf("rating should be nil when absent")
	}
	// Place: LocationCreated (IPTC Extension) wins over the flat City.
	if heic.City != "Exampleville" || heic.State != "Example State" ||
		heic.Country != "United States" || heic.CountryCode != "US" ||
		heic.Sublocation != "Example Landing" {
		t.Errorf("heic place: %+v", heic)
	}
	// exiftool renders several keywords as a JSON array.
	if got := heic.Keywords; len(got) != 2 || got[0] != "Landscape" || got[1] != "Mountains" {
		t.Errorf("heic keywords: %+v", got)
	}

	jpg := metas[1]
	if jpg.Rating == nil || *jpg.Rating != 4 {
		t.Errorf("rating: %+v", jpg.Rating)
	}
	if jpg.Title != "Sunset" || jpg.Description != "Golden hour" {
		t.Errorf("title/description: %+v", jpg)
	}
	if jpg.GPSLat != nil {
		t.Errorf("gps should be nil when absent")
	}
	// Place from IPTC-IIM only (Province-State / Country-PrimaryLocationName).
	if jpg.City != "Sampleton" || jpg.State != "EX" || jpg.Country != "USA" {
		t.Errorf("jpg place: %+v", jpg)
	}
	// A single keyword comes back as a bare string, not an array.
	if got := jpg.Keywords; len(got) != 1 || got[0] != "Sunset" {
		t.Errorf("jpg keywords: %+v", got)
	}

	bare := metas[2]
	if bare.Date != "" || bare.Camera != "" || bare.Rating != nil {
		t.Errorf("bare file should have zero values: %+v", bare)
	}
	if bare.City != "" || bare.State != "" || bare.Country != "" {
		t.Errorf("bare file should have no place: %+v", bare)
	}
	if len(bare.Keywords) != 0 {
		t.Errorf("bare file should have no keywords: %+v", bare.Keywords)
	}
}

// TestParseAcceptsNumericTextTags is the field report from 2026-08-25: a
// scan of a real "Pictures" library failed on about a hundred files with
//
//	parsing exiftool output: json: cannot unmarshal number into Go struct
//	field rawMeta.Description of type string
//
// exiftool types a JSON value from what the tag *contains*, not from what it
// is declared to hold, so a Description of "0" arrives as a bare number. Old
// scanned photos are full of numeric junk in text tags, and refusing to index
// them is not the scanner's call to make.
func TestParseAcceptsNumericTextTags(t *testing.T) {
	metas, err := Parse([]byte(`[{
		"SourceFile": "/m/a.jpg",
		"Description": 0,
		"Title": 2004,
		"ImageDescription": 12.5,
		"Model": 300,
		"City": 90210,
		"DateTimeOriginal": "2004:05:06 07:08:09"
	}]`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(metas) != 1 {
		t.Fatalf("got %d metas, want 1", len(metas))
	}
	m := metas[0]
	// The number is kept as exiftool rendered it rather than reformatted,
	// so what is indexed is what the file says.
	if m.Description != "12.5" {
		t.Errorf("description: got %q, want %q", m.Description, "12.5")
	}
	if m.Title != "2004" {
		t.Errorf("title: got %q, want %q", m.Title, "2004")
	}
	if m.Camera != "300" {
		t.Errorf("camera: got %q, want %q", m.Camera, "300")
	}
	if m.City != "90210" {
		t.Errorf("city: got %q, want %q", m.City, "90210")
	}
	if m.Date != "2004-05-06 07:08:09" {
		t.Errorf("date: got %q", m.Date)
	}
}

// TestParseIsolatesABadRecord is the other half of that field report, and the
// reason it read as ~100 failures rather than a handful.
//
// A batch is up to photoBatchSize (48) files in one exiftool invocation, and
// the output used to be decoded as a single array — so one record the decoder
// tripped over failed every file beside it. A file with unreadable metadata is
// a fact about that file, not about the 47 it was scanned with.
func TestParseIsolatesABadRecord(t *testing.T) {
	metas, diag, err := parseRecords([]byte(`[
		{"SourceFile": "/m/good1.jpg", "Title": "One"},
		{"SourceFile": "/m/bad.jpg", "Rating": "not a number"},
		{"SourceFile": "/m/good2.jpg", "Title": "Two"}
	]`))
	if err != nil {
		t.Fatalf("parseRecords: %v", err)
	}
	if len(metas) != 2 {
		t.Fatalf("got %d metas, want the 2 good ones: %+v", len(metas), metas)
	}
	if metas[0].Title != "One" || metas[1].Title != "Two" {
		t.Errorf("the good records did not survive: %+v", metas)
	}
	// The bad one is reported in exiftool's own per-file shape, so
	// scan.photoUpdate can attribute it and that file alone stays pending.
	if len(diag) != 1 {
		t.Fatalf("got %d diagnostics, want 1: %v", len(diag), diag)
	}
	if !strings.Contains(diag[0], "/m/bad.jpg") {
		t.Errorf("the diagnostic must name the file: %q", diag[0])
	}
}

// Output that is not a JSON array at all means exiftool itself failed, which
// is a different thing from one file being odd, and still an error.
func TestParseRejectsNonArrayOutput(t *testing.T) {
	if _, err := Parse([]byte(`exiftool: command not found`)); err == nil {
		t.Error("want an error for non-JSON output, got nil")
	}
}
