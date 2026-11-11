package convert

import "fmt"

// Quality is the audio re-encode preset. It only ever applies to a stream
// that cannot be stream-copied — a conversion whose audio copies ignores it
// entirely, so raising it never costs anything on files that did not need
// it.
//
// The ladder mirrors iTunes' import presets, which is the closest thing to a
// convention users already have: its "High Quality" was 128 kbps and iTunes
// Plus was 256. Medium is the default because 192 kbps AAC is transparent for
// anything a legacy container realistically holds.
type Quality string

const (
	QualityLow    Quality = "low"
	QualityMedium Quality = "medium"
	QualityHigh   Quality = "high"

	// DefaultQuality is used when a library has no preset stored, which is
	// every library until an admin sets one.
	DefaultQuality = QualityMedium
)

// Qualities lists the valid presets in ascending order, for CLI help,
// validation messages and the dashboard's select.
var Qualities = []Quality{QualityLow, QualityMedium, QualityHigh}

// bitrates maps each preset to its AAC target.
var bitrates = map[Quality]string{
	QualityLow:    "128k",
	QualityMedium: "192k",
	QualityHigh:   "256k",
}

// Bitrate is the ffmpeg -b:a value for the preset. An unrecognized or empty
// Quality resolves to the default rather than erroring, so a hand-edited
// database row can never make a conversion fail.
func (q Quality) Bitrate() string {
	if b, ok := bitrates[q.OrDefault()]; ok {
		return b
	}
	return bitrates[DefaultQuality]
}

// OrDefault resolves the empty string to DefaultQuality. Storing "" rather
// than "medium" is what lets the default be changed later without rewriting
// every library row.
func (q Quality) OrDefault() Quality {
	if q == "" {
		return DefaultQuality
	}
	return q
}

// Valid reports whether q is a known preset. The empty string is valid and
// means "use the default".
func (q Quality) Valid() bool {
	if q == "" {
		return true
	}
	_, ok := bitrates[q]
	return ok
}

// ParseQuality validates a user-supplied preset name.
func ParseQuality(s string) (Quality, error) {
	q := Quality(s)
	if !q.Valid() {
		return "", fmt.Errorf("unknown quality %q (want %s, %s or %s)",
			s, QualityLow, QualityMedium, QualityHigh)
	}
	return q, nil
}

// String renders the preset with its bitrate, for CLI output.
func (q Quality) String() string {
	r := q.OrDefault()
	return fmt.Sprintf("%s (AAC %s)", string(r), r.Bitrate())
}
