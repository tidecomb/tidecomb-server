package server

import (
	"fmt"
	"strings"
	"testing"
)

// TestJobLogTailBounded proves the ring actually drops its oldest lines
// once maxJobLogLines is exceeded, rather than growing without bound —
// the stated reason a per-job log is a ring buffer at all (this item's own
// stage 5 text).
func TestJobLogTailBounded(t *testing.T) {
	l := newJobLog()
	for i := 0; i < maxJobLogLines+10; i++ {
		l.append(fmt.Sprintf("line %d", i))
	}
	lines := strings.Split(l.tail(0), "\n")
	if got := len(lines); got != maxJobLogLines {
		t.Fatalf("kept %d lines, want exactly %d", got, maxJobLogLines)
	}
	// The oldest 10 lines (0..9) must have been evicted; the ring keeps
	// the most recent maxJobLogLines.
	if want := "line 10"; lines[0] != want {
		t.Errorf("oldest kept line = %q, want %q", lines[0], want)
	}
	if want := fmt.Sprintf("line %d", maxJobLogLines+9); lines[len(lines)-1] != want {
		t.Errorf("newest line = %q, want %q", lines[len(lines)-1], want)
	}
}

// TestJobLogTailN proves tail(n) returns only the n most recent lines.
func TestJobLogTailN(t *testing.T) {
	l := newJobLog()
	for i := 0; i < 5; i++ {
		l.append(fmt.Sprintf("line %d", i))
	}
	if got, want := l.tail(2), "line 3\nline 4"; got != want {
		t.Errorf("tail(2) = %q, want %q", got, want)
	}
	// n <= 0 means every line kept.
	if got := strings.Split(l.tail(0), "\n"); len(got) != 5 {
		t.Errorf("tail(0) = %v, want all 5 lines", got)
	}
}

// TestJobLogTailEmpty proves an untouched ring reports an empty tail, not
// a single blank line — strings.Join of a nil slice, not strings.Split of
// "" (which would be [""]).
func TestJobLogTailEmpty(t *testing.T) {
	if got := newJobLog().tail(0); got != "" {
		t.Errorf("tail of an empty ring = %q, want empty", got)
	}
}
