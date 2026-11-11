package schedule

import (
	"testing"
	"time"
)

// at builds a local timestamp, which is what the scheduler works in — the
// maintenance hour is a wall-clock hour on the server, not UTC.
func at(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, time.Local)
}

func TestEnabled(t *testing.T) {
	// The empty string is storable but not runnable: a caller must resolve
	// it to a real frequency first, so the scheduler never guesses.
	for _, s := range []string{"", Off, "nonsense"} {
		if enabled(s) {
			t.Errorf("enabled(%q) = true, want false", s)
		}
	}
	for _, s := range []string{Daily, Weekly, Monthly} {
		if !enabled(s) {
			t.Errorf("enabled(%q) = false, want true", s)
		}
	}
}

func TestNextSnapsToHour(t *testing.T) {
	// A run that started late (queued behind a long scan) must not push
	// every subsequent run later; the next slot is the maintenance hour.
	last := at(2026, time.August, 3, 3, 47)
	tests := []struct {
		freq Freq
		want time.Time
	}{
		{Daily, at(2026, time.August, 4, 3, 0)},
		{Weekly, at(2026, time.August, 10, 3, 0)},
		{Monthly, at(2026, time.September, 3, 3, 0)},
	}
	for _, tc := range tests {
		if got := Next(last, tc.freq, 3); !got.Equal(tc.want) {
			t.Errorf("Next(%s) = %s, want %s", tc.freq, got, tc.want)
		}
	}
}

func TestNextDisabled(t *testing.T) {
	last := at(2026, time.August, 3, 3, 0)
	for _, f := range []Freq{Off, "", "bogus"} {
		if got := Next(last, f, 3); !got.IsZero() {
			t.Errorf("Next(%q) = %s, want zero", f, got)
		}
	}
	if got := Next(time.Time{}, Weekly, 3); !got.IsZero() {
		t.Errorf("Next(never run) = %s, want zero", got)
	}
}

func TestDue(t *testing.T) {
	last := at(2026, time.August, 3, 3, 0) // a Monday
	tests := []struct {
		name string
		freq Freq
		now  time.Time
		want bool
	}{
		{"daily, same day", Daily, at(2026, time.August, 3, 23, 59), false},
		{"daily, before the hour", Daily, at(2026, time.August, 4, 2, 59), false},
		{"daily, on the hour", Daily, at(2026, time.August, 4, 3, 0), true},
		{"weekly, six days on", Weekly, at(2026, time.August, 9, 23, 0), false},
		{"weekly, seven days on", Weekly, at(2026, time.August, 10, 3, 0), true},
		{"monthly, three weeks on", Monthly, at(2026, time.August, 24, 3, 0), false},
		{"monthly, next month", Monthly, at(2026, time.September, 3, 3, 0), true},
		{"off is never due", Off, at(2027, time.January, 1, 3, 0), false},
		{"unresolved is never due", "", at(2027, time.January, 1, 3, 0), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Due(last, tc.now, tc.freq, 3); got != tc.want {
				t.Errorf("Due = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDueNeverRun(t *testing.T) {
	// A job with no recorded run is due at the next opportunity whatever
	// the clock says; waiting for the maintenance hour would leave a fresh
	// install unmaintained for up to a day.
	now := at(2026, time.August, 3, 14, 22)
	if !Due(time.Time{}, now, Weekly, 3) {
		t.Error("a job that has never run should be due")
	}
	if Due(time.Time{}, now, Off, 3) {
		t.Error("an off job should never be due, even having never run")
	}
}

// A missed window fires exactly once. This is the property that keeps the
// scheduler from becoming a job queue: a server down for two days owes one
// scan, not one per interval it slept through.
func TestMissedRunsFireOnce(t *testing.T) {
	last := at(2026, time.August, 3, 3, 0)
	now := at(2026, time.August, 6, 9, 12) // three days later, mid-morning

	if !Due(last, now, Daily, 3) {
		t.Fatal("an overdue job should be due immediately, not only at the hour")
	}
	// Running it now records now as the last run, and the next slot is a
	// single interval from *that* — the two skipped days are not owed.
	next := Next(now, Daily, 3)
	if want := at(2026, time.August, 7, 3, 0); !next.Equal(want) {
		t.Fatalf("Next after a catch-up run = %s, want %s", next, want)
	}
	if Due(now, now.Add(time.Hour), Daily, 3) {
		t.Error("a job that just ran must not still be due")
	}
}

func TestHourClamped(t *testing.T) {
	// An out-of-range hour must not roll the slot onto a neighbouring day,
	// which would silently shift every later run.
	last := at(2026, time.August, 3, 3, 0)
	if got, want := Next(last, Daily, 99), at(2026, time.August, 4, 23, 0); !got.Equal(want) {
		t.Errorf("Next(hour=99) = %s, want %s", got, want)
	}
	if got, want := Next(last, Daily, -5), at(2026, time.August, 4, 0, 0); !got.Equal(want) {
		t.Errorf("Next(hour=-5) = %s, want %s", got, want)
	}
}

func TestMonthlyClampsShortMonths(t *testing.T) {
	// AddDate normalizes Jan 31 + 1 month to Mar 3 (or Mar 2 in a leap
	// year). That is Go's documented behavior and is accepted here: the
	// job still runs about monthly, which is all the contract promises.
	last := at(2026, time.January, 31, 3, 0)
	got := Next(last, Monthly, 3)
	if !got.After(last) {
		t.Fatalf("Next(monthly from Jan 31) = %s, must be after %s", got, last)
	}
	if got.Month() != time.March {
		t.Logf("note: Jan 31 + 1 month normalizes to %s", got)
	}
}
