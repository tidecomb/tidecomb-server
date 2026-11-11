package geo

import "testing"

func TestParseISO6709(t *testing.T) {
	cases := []struct {
		in       string
		lat, lon float64
		alt      *float64
		ok       bool
	}{
		{"+36.5162-121.9401+021.950/", 36.5162, -121.9401, f(21.950), true}, // Apple MOV
		{"+36.5162-121.9401/", 36.5162, -121.9401, nil, true},               // no altitude
		{"+36.5162-121.9401", 36.5162, -121.9401, nil, true},                // no trailing slash
		{"-33.8688+151.2093/", -33.8688, 151.2093, nil, true},               // southern/eastern
		{"", 0, 0, nil, false},                     // empty
		{"garbage", 0, 0, nil, false},              // no numbers
		{"+36.5162/", 0, 0, nil, false},            // only one field
		{"+3630.972-12156.406/", 0, 0, nil, false}, // packed DDMM: out of range, rejected
	}
	for _, c := range cases {
		lat, lon, alt, ok := ParseISO6709(c.in)
		if ok != c.ok {
			t.Errorf("%q: ok=%v want %v", c.in, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		if lat != c.lat || lon != c.lon {
			t.Errorf("%q: got %v,%v want %v,%v", c.in, lat, lon, c.lat, c.lon)
		}
		if (alt == nil) != (c.alt == nil) || (alt != nil && *alt != *c.alt) {
			t.Errorf("%q: alt=%v want %v", c.in, alt, c.alt)
		}
	}
}

func f(v float64) *float64 { return &v }
