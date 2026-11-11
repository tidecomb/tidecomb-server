// Package geo parses geographic coordinates from the string forms used
// by media containers. The video location standard is ISO 6709: a run of
// sign-prefixed numbers "±latitude±longitude(±altitude)/" — the same
// value QuickTime stores under com.apple.quicktime.location.ISO6709 and
// MP4 stores in the udta '©xyz' atom (ffmpeg's `location` tag).
package geo

import (
	"regexp"
	"strconv"
)

// signedNumber matches one ISO 6709 field: a sign followed by a decimal.
var signedNumber = regexp.MustCompile(`[+-]\d+(?:\.\d+)?`)

// ParseISO6709 parses the decimal-degrees form of an ISO 6709 string
// (e.g. "+36.5162-121.9401+021.950/") into latitude, longitude, and an
// optional altitude in meters. It returns ok=false when the string does
// not contain at least a lat/lon pair or the values fall outside valid
// ranges — which also rejects the packed DDMM/DDMMSS degree forms this
// parser deliberately does not decode (phones/cameras emit decimal
// degrees for the video location atom).
func ParseISO6709(s string) (lat, lon float64, alt *float64, ok bool) {
	fields := signedNumber.FindAllString(s, -1)
	if len(fields) < 2 {
		return 0, 0, nil, false
	}
	lat, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, 0, nil, false
	}
	lon, err = strconv.ParseFloat(fields[1], 64)
	if err != nil {
		return 0, 0, nil, false
	}
	if lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return 0, 0, nil, false
	}
	if len(fields) >= 3 {
		if a, err := strconv.ParseFloat(fields[2], 64); err == nil {
			alt = &a
		}
	}
	return lat, lon, alt, true
}
