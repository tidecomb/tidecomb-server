package synccap

import (
	"reflect"
	"testing"
)

// TestShouldTranscode is the cap's core correctness property: a source at
// or below the cap is left alone. 96k source, 128k cap is the exact case
// named on the tracker item — a 256k track downsizing while a 96k voice
// recording in the same collection is never touched.
func TestShouldTranscode(t *testing.T) {
	cases := []struct {
		name      string
		bitrate   Bitrate
		sourceBps int64
		want      bool
	}{
		{"96k source under 128k cap: skip", Bitrate128, 96_000, false},
		{"128k source at 128k cap: skip (at, not just below)", Bitrate128, 128_000, false},
		{"256k source over 128k cap: transcode", Bitrate128, 256_000, true},
		{"192k source just over 160k cap: transcode", Bitrate160, 192_000, true},
		// The 5% tolerance band, found testing the feature against real
		// files: a "128k" source's whole-file bitrate (VBR variance, ID3/
		// cover-art overhead) routinely measures a little over the nominal
		// cap without being a meaningfully higher-bitrate file.
		{"real 128k file measuring 129496 (VBR/overhead): skip", Bitrate128, 129_496, false},
		{"real 128k file measuring 129477 (VBR/overhead): skip", Bitrate128, 129_477, false},
		{"exactly at the 5% tolerance boundary (134400): skip", Bitrate128, 134_400, false},
		{"just past the 5% tolerance boundary (134401): transcode", Bitrate128, 134_401, true},
		{"unknown source bitrate (0): skip rather than guess", Bitrate128, 0, false},
		{"negative source bitrate: skip rather than guess", Bitrate128, -1, false},
		{"invalid cap never triggers a transcode", Bitrate("144k"), 999_000, false},
		{"empty cap (no cap set) never triggers a transcode", Bitrate(""), 999_000, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ShouldTranscode(c.bitrate, c.sourceBps); got != c.want {
				t.Errorf("ShouldTranscode(%q, %d) = %v, want %v", c.bitrate, c.sourceBps, got, c.want)
			}
		})
	}
}

// TestArgsEmitsTheMappedValue guards the internal/photoconvert/quality.go
// lesson: the args ffmpeg receives must be the validated cap's own value,
// not whatever a caller happened to pass — which for this package (unlike
// photoconvert's perceptual-to-CRF formula) means proving there is no
// formula at all, just a pass-through of an already-validated enum member.
func TestArgsEmitsTheMappedValue(t *testing.T) {
	for _, b := range Bitrates {
		t.Run(string(b), func(t *testing.T) {
			got, err := Args(b)
			if err != nil {
				t.Fatalf("Args(%q): %v", b, err)
			}
			want := []string{"-c:a", "aac", "-b:a", string(b)}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Args(%q) = %v, want %v", b, got, want)
			}
		})
	}
}

// TestArgsRejectsAnUnmappedValue: an unvalidated or garbage string must
// never reach ffmpeg's -b:a unmapped, whether it looks plausible ("144k",
// off the ladder) or not ("", "loud").
func TestArgsRejectsAnUnmappedValue(t *testing.T) {
	for _, bad := range []Bitrate{"", "144k", "loud", "128", "128kbps"} {
		if args, err := Args(bad); err == nil {
			t.Errorf("Args(%q) = %v, <nil>, want an error", bad, args)
		}
	}
}

// TestBitrateValid: the empty string is deliberately NOT a valid Bitrate
// here, unlike convert.Quality — "no cap" is a Collection-level state a
// caller filters out before ever constructing a Bitrate (see
// ShouldTranscode's own empty-cap case above).
func TestBitrateValid(t *testing.T) {
	for _, b := range Bitrates {
		if !b.Valid() {
			t.Errorf("%q should be valid", b)
		}
	}
	for _, b := range []Bitrate{"", "144k", "0k", "128"} {
		if b.Valid() {
			t.Errorf("%q should not be valid", b)
		}
	}
}
