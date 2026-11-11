package geo

import "testing"

// The test coordinate is deliberately asymmetric in every way that matters:
// the two values differ in sign, in magnitude and in integer part, so a
// latitude/longitude transposition cannot pass by coincidence. That is the
// failure this whole file exists to catch — see the ordering note in coords.go.
const (
	wantLat = 41.40338
	wantLon = -2.17403
)

func TestParseCoordinates(t *testing.T) {
	forms := []string{
		"41.40338, -2.17403",
		"41.40338,-2.17403",
		"41.40338 -2.17403",
		"  41.40338 ,  -2.17403  ",
		"(41.40338, -2.17403)",
		"41.40338,-2.17403/",
		"41.40338 N, 2.17403 W",
		"41.40338N,2.17403W",
		"N41.40338, W2.17403",
	}
	for _, in := range forms {
		lat, lon, err := ParseCoordinates(in)
		if err != nil {
			t.Errorf("ParseCoordinates(%q): unexpected error %v", in, err)
			continue
		}
		if lat != wantLat || lon != wantLon {
			t.Errorf("ParseCoordinates(%q) = (%v, %v), want (%v, %v)",
				in, lat, lon, wantLat, wantLon)
		}
	}
}

// The space-separated form is the one decimal degrees are conventionally
// written in, and the first field report on this feature assumed it had been
// rejected. It had not been — the failure was a write error further down — but
// nothing pinned it, so it is pinned now, with the exact value from that
// report.
func TestParseCoordinatesAcceptsTheSpaceSeparatedForm(t *testing.T) {
	for _, in := range []string{
		"38.64779 -90.50964",
		"38.64779  -90.50964",
		"38.64779\t-90.50964",
		" 38.64779 -90.50964 ",
		"38.64779, -90.50964",
		"38.64779,-90.50964",
	} {
		lat, lon, err := ParseCoordinates(in)
		if err != nil {
			t.Errorf("ParseCoordinates(%q): %v", in, err)
			continue
		}
		if lat != 38.64779 || lon != -90.50964 {
			t.Errorf("ParseCoordinates(%q) = (%v, %v)", in, lat, lon)
		}
	}
}

// Latitude comes first. A pair that is valid in both orders must not be
// accepted in the wrong one, which is the only way this mistake shows up:
// both numbers are in range, so nothing rejects it and the pin lands
// somewhere plausible but wrong.
func TestParseCoordinatesIsLatitudeFirst(t *testing.T) {
	lat, lon, err := ParseCoordinates("2.17403, 41.40338")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if lat != 2.17403 || lon != 41.40338 {
		t.Errorf("got (%v, %v), want (2.17403, 41.40338) — latitude is the first field", lat, lon)
	}
}

func TestParseCoordinatesRejects(t *testing.T) {
	bad := []struct{ in, why string }{
		{"", "empty"},
		{"   ", "blank"},
		{"41.40338", "only one value"},
		{"41.40338, ", "missing longitude"},
		{"91.0, 2.0", "latitude out of range"},
		{"-91.0, 2.0", "latitude out of range, negative"},
		{"41.0, 181.0", "longitude out of range"},
		{"41.0, -181.0", "longitude out of range, negative"},
		{`41°24'12.2"N 2°10'26.5"E`, "degrees/minutes/seconds"},
		{"41.40338, east", "not a number"},
		{"here, there", "not numbers"},
		{"-33.8688 N, 151.2093 E", "sign given twice and disagreeing"},
	}
	for _, c := range bad {
		if _, _, err := ParseCoordinates(c.in); err == nil {
			t.Errorf("ParseCoordinates(%q): want an error (%s), got nil", c.in, c.why)
		}
	}
}

// The DMS rejection names the format it wants, because the user pasted
// something reasonable and needs to know what to paste instead.
func TestParseCoordinatesDMSMessageIsActionable(t *testing.T) {
	_, _, err := ParseCoordinates(`41°24'12.2"N`)
	if err == nil {
		t.Fatal("want an error")
	}
	if want := "decimal degrees"; !contains(err.Error(), want) {
		t.Errorf("error %q does not mention %q", err, want)
	}
}

func TestFormatCoordinatesRoundTrips(t *testing.T) {
	s := FormatCoordinates(wantLat, wantLon)
	if s != "41.40338, -2.17403" {
		t.Errorf("FormatCoordinates = %q", s)
	}
	lat, lon, err := ParseCoordinates(s)
	if err != nil {
		t.Fatalf("re-parsing our own output: %v", err)
	}
	if lat != wantLat || lon != wantLon {
		t.Errorf("round trip gave (%v, %v), want (%v, %v)", lat, lon, wantLat, wantLon)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
