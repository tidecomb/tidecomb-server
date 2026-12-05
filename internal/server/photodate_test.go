package server

import "testing"

func TestDropUnchangedPhotoDate(t *testing.T) {
	str := func(s string) *string { return &s }
	const stored = "2026-04-20 13:21:48.949-07:00"

	cases := []struct {
		name     string
		date     *string
		stored   string
		wantDrop bool
	}{
		{"echoed unchanged", str(stored), stored, true},
		{"echoed with padding", str(" " + stored + " "), stored, true},
		{"changed", str("2026-04-21 13:21:48"), stored, false},
		{"cleared", str(""), stored, false},
		{"not sent", nil, stored, false},
		// A record with no date has nothing to compare: an empty date is the
		// caller asking to clear, and must still reach the writer.
		{"empty record, empty date", str(""), "", false},
	}
	for _, c := range cases {
		p := tagPatch{Date: c.date}
		dropUnchangedPhotoDate(&p, &c.stored)
		if got := p.Date == nil && c.date != nil; got != c.wantDrop {
			t.Errorf("%s: dropped = %v, want %v", c.name, got, c.wantDrop)
		}
	}
}
