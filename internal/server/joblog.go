// The per-job captured-output log
// (TC-0132, stage
// 5) — the detail page's answer to "what is this job actually saying",
// which today only reaches the caller as an eventual error string once a
// pass has already failed.
package server

import (
	"fmt"
	"strings"
	"sync"
)

// maxJobLogLines bounds a per-job ring buffer. Bounded, not unbounded: this
// is process memory held for a job's whole run, and a batch pass over a
// large selection can run for hours, emitting far more output than any
// detail page needs to show — the same reasoning maxLogTail (serverinfo.go)
// gives for the server log, sized generously enough that a real ffmpeg run
// under "-v error" never comes close to it.
const maxJobLogLines = 2000

// jobLog is a bounded live ring buffer of output lines, fed by
// remux.Spec.OnOutput (stage 2) as a job's ffmpeg process runs. One belongs
// to a single job and is discarded with it — in-memory only, like every
// registry it lives beside (see this item's decisions section).
type jobLog struct {
	mu    sync.Mutex
	lines []string
	// dropped counts lines the ring has let go, so a saved copy can say
	// how many it is missing rather than silently starting mid-run.
	dropped int
}

// newJobLog returns a ring ready to append to.
func newJobLog() *jobLog {
	return &jobLog{}
}

// append adds one line, dropping the oldest once the ring is full.
func (l *jobLog) append(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.lines) >= maxJobLogLines {
		l.lines = l.lines[1:]
		l.dropped++
	}
	l.lines = append(l.lines, line)
}

// tail returns up to n of the most recent lines, oldest first, joined with
// "\n" — the same shape GET /api/server-log's tail takes. n <= 0 means
// every line currently kept.
func (l *jobLog) tail(n int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	lines := l.lines
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// maxSavedJobLogBytes caps a job's output as persisted to job_history_log
// (jobhistory.go). The ring's line cap bounds memory, not bytes: 2000
// lines of a pathological ffmpeg run could each be long. One encode plus a
// quality-check report is a few KiB, so this only ever bites on a run that
// was not going to be read in full anyway.
const maxSavedJobLogBytes = 256 << 10

// saved is the whole log as it should be persisted: every kept line,
// oldest first, trimmed from the front to fit maxBytes, and led by one
// marker line when anything is missing — whether the ring dropped it or
// the byte cap did — so a reader knows the output starts mid-run.
func (l *jobLog) saved(maxBytes int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	lines := l.lines
	size := 0
	keep := len(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		n := len(lines[i]) + 1 // its "\n"
		if size+n > maxBytes {
			break
		}
		size += n
		keep = i
	}
	dropped := l.dropped + keep
	body := strings.Join(lines[keep:], "\n")
	if dropped == 0 {
		return body
	}
	marker := fmt.Sprintf("… %d earlier lines not kept", dropped)
	if body == "" {
		return marker
	}
	return marker + "\n" + body
}
