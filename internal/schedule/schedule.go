package schedule

import "time"

// A Freq is how often a job runs. The empty string means "unset"; each
// caller resolves it to its own default (see config.Library's accessors),
// so a default can change in one place without rewriting stored rows.
type Freq = string

const (
	// Off disables a job entirely.
	Off = "off"
	// Daily, Weekly and Monthly step by calendar units, not by fixed
	// durations, so a monthly job lands on the same day of the month and
	// a daily job does not drift across a DST boundary.
	Daily   = "daily"
	Weekly  = "weekly"
	Monthly = "monthly"
)

// enabled reports whether f names a frequency that actually runs.
//
// There is deliberately no exported Valid/Freqs here. Which frequencies a
// given setting accepts is narrower than what this package can express — a
// scan may not be monthly — so validation belongs with the setting, in
// config.ScanSchedules/LogSchedules and config.validFrequency, which also
// own the user-facing error text. A laxer check exported from here would
// only invite callers to use the wrong one.
func enabled(f Freq) bool {
	switch f {
	case Daily, Weekly, Monthly:
		return true
	}
	return false
}

// Next returns the instant at which a job last run at last becomes due
// again, snapped to hour o'clock in last's location. It returns the zero
// time when the job never runs (Off, or an unresolved/unknown frequency).
//
// Snapping to the hour is what keeps runs from drifting: a weekly job that
// happened to start at 03:47 because it queued behind a long scan is still
// due at 03:00 the following week, not 03:47 and then 04:31.
//
// A zero last means "never run", which is due immediately.
func Next(last time.Time, f Freq, hour int) time.Time {
	if !enabled(f) {
		return time.Time{}
	}
	if last.IsZero() {
		return time.Time{} // never run: due now, with no meaningful slot
	}
	hour = clampHour(hour)
	// Build the run's nominal slot (the maintenance hour on the day it
	// ran) and step from there, so the result is independent of the
	// minute the previous run actually started at.
	slot := time.Date(last.Year(), last.Month(), last.Day(), hour, 0, 0, 0, last.Location())
	switch f {
	case Daily:
		return slot.AddDate(0, 0, 1)
	case Monthly:
		return slot.AddDate(0, 1, 0)
	default: // Weekly
		return slot.AddDate(0, 0, 7)
	}
}

// Due reports whether a job last run at last should run at now.
//
// A job that has never run (zero last) is due immediately. A job whose due
// instant passed while the server was down is due once, at the next call —
// not once per interval missed. This is a scheduler, not a job queue: if
// the server was off for two days the right answer is one scan now, not
// sixteen.
func Due(last, now time.Time, f Freq, hour int) bool {
	if !enabled(f) {
		return false
	}
	if last.IsZero() {
		return true
	}
	return !now.Before(Next(last, f, hour))
}

// clampHour keeps an out-of-range configured hour from producing a slot on
// a neighbouring day, which would silently shift every subsequent run.
func clampHour(h int) int {
	if h < 0 {
		return 0
	}
	if h > 23 {
		return 23
	}
	return h
}
