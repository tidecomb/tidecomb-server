package geo

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ⚠️ Coordinates are written and read here as (latitude, longitude), in that
// order, because that is the order people type, read and paste them: every
// maps application's "copy coordinates" produces "lat, lon", and the file
// detail view has always displayed them that way.
//
// The stored form is the opposite. A GeoJSON point is [longitude, latitude]
// (db.GeoPoint.Coordinates, and the gps_lon/gps_lat generated columns read
// coordinates[0]/[1] accordingly), and the bbox wire format is lon-first too.
//
// Both orders are correct in their own layer and neither can be changed, so
// the transposition has to be caught at the boundary instead. That is what
// this file is for: every crossing between user text and stored coordinates
// goes through a named function here rather than through an inline pair, so a
// swap is a compile error or a test failure rather than a pin in the wrong
// hemisphere.

// maxLatitude and maxLongitude bound a valid coordinate. A latitude outside
// ±90 is not a place; a longitude outside ±180 is a lap of the planet.
const (
	maxLatitude  = 90.0
	maxLongitude = 180.0
)

// ParseCoordinates reads a capture location typed or pasted by a user, in
// decimal degrees, latitude first.
//
// One field rather than two is a deliberate product decision: the motivating
// workflow is pasting the same coordinate onto a large batch of photos, and a
// single field is what every "copy coordinates" affordance produces.
//
// It is tolerant about how the pair is written, because the point is to accept
// a paste:
//
//	41.40338, 2.17403      the common form
//	41.40338 2.17403       space-separated
//	(41.40338, 2.17403)    parenthesized
//	41.40338,2.17403/      the tail a geo: URI leaves behind
//	41.40338 N, 2.17403 E  with hemisphere letters, either side of the number
//
// It is strict about what the pair means: both parts must parse, and both must
// be in range. Degrees-minutes-seconds is rejected with a message naming
// decimal degrees rather than being guessed at — 41°24'12.2"N is a plausible
// paste, and silently misreading it would write a wrong location into a file
// permanently.
func ParseCoordinates(s string) (lat, lon float64, err error) {
	t := strings.TrimSpace(s)
	// A geo: URI or a copied map URL often arrives with these wrapped around
	// or trailing the pair.
	t = strings.Trim(t, "()[]")
	t = strings.TrimSuffix(t, "/")
	t = strings.TrimSpace(t)
	if t == "" {
		return 0, 0, fmt.Errorf("no coordinates given")
	}
	if strings.ContainsAny(t, "°'\"′″") {
		return 0, 0, fmt.Errorf("coordinates must be in decimal degrees " +
			`(e.g. "41.40338, 2.17403"), not degrees/minutes/seconds`)
	}

	parts := splitPair(t)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf(`coordinates must be "latitude, longitude" `+
			`in decimal degrees (e.g. "41.40338, 2.17403"), got %q`, s)
	}

	lat, err = parseDegrees(parts[0], "latitude", "NS")
	if err != nil {
		return 0, 0, err
	}
	lon, err = parseDegrees(parts[1], "longitude", "EW")
	if err != nil {
		return 0, 0, err
	}
	if math.Abs(lat) > maxLatitude {
		return 0, 0, fmt.Errorf("latitude %g is out of range (-90 to 90)", lat)
	}
	if math.Abs(lon) > maxLongitude {
		return 0, 0, fmt.Errorf("longitude %g is out of range (-180 to 180)", lon)
	}
	return lat, lon, nil
}

// splitPair separates the two halves of a coordinate string on a comma when
// there is one, and on whitespace otherwise. Comma first, because a decimal
// comma is not accepted anywhere here — the fields are parsed as Go floats,
// which use a point — so a comma is unambiguously the separator.
func splitPair(t string) []string {
	if strings.Contains(t, ",") {
		return strings.SplitN(t, ",", 2)
	}
	return strings.Fields(t)
}

// parseDegrees reads one half of the pair: a signed decimal number, optionally
// carrying a hemisphere letter on either side. A hemisphere letter and a
// negative sign are not allowed to disagree ("-33.8 N"), because one of the
// two is a mistake and guessing which would put the pin in the wrong place.
func parseDegrees(field, name, hemispheres string) (float64, error) {
	v := strings.TrimSpace(field)
	if v == "" {
		return 0, fmt.Errorf("%s is missing", name)
	}
	sign := 1.0
	hemi := byte(0)
	for _, cut := range []func(string) (string, bool){
		func(s string) (string, bool) { // trailing letter: "41.4 N"
			if len(s) > 0 && strings.IndexByte(hemispheres, upper(s[len(s)-1])) >= 0 {
				hemi = upper(s[len(s)-1])
				return strings.TrimSpace(s[:len(s)-1]), true
			}
			return s, false
		},
		func(s string) (string, bool) { // leading letter: "N 41.4"
			if len(s) > 0 && strings.IndexByte(hemispheres, upper(s[0])) >= 0 {
				hemi = upper(s[0])
				return strings.TrimSpace(s[1:]), true
			}
			return s, false
		},
	} {
		var found bool
		if v, found = cut(v); found {
			break
		}
	}
	if hemi == 'S' || hemi == 'W' {
		sign = -1
	}

	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("%s %q is not a decimal number", name, strings.TrimSpace(field))
	}
	if hemi != 0 && f < 0 {
		return 0, fmt.Errorf("%s %q gives a sign twice, and they disagree",
			name, strings.TrimSpace(field))
	}
	return sign * f, nil
}

func upper(b byte) byte {
	if b >= 'a' && b <= 'z' {
		return b - 32
	}
	return b
}

// FormatCoordinates renders a location the way ParseCoordinates accepts it,
// latitude first, so a value read out of a file can be shown in an edit field
// and written straight back unchanged.
//
// Five decimals is about a metre, which is finer than any consumer GPS and
// matches what the file detail view has always displayed.
func FormatCoordinates(lat, lon float64) string {
	return strconv.FormatFloat(lat, 'f', 5, 64) + ", " + strconv.FormatFloat(lon, 'f', 5, 64)
}
