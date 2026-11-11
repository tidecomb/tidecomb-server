//go:build !windows

package hls

import (
	"os"
	"syscall"
)

// suspend halts the producer where it stands, leaving it able to carry on
// from exactly that point. This is what keeps a session's disk footprint
// bounded without paying for a restart every time the window fills: an
// encoder that is 16 seconds ahead of the playhead is simply frozen, and
// thawed when the viewer catches up.
//
// SIGSTOP reaches ffmpeg itself even though internal/nice may have put
// nice(1) in front of it, because nice execs into its target rather than
// forking — the same single-PID property that makes context cancellation
// work there.
func suspend(p *os.Process) error { return p.Signal(syscall.SIGSTOP) }

// resume continues a suspended producer.
func resume(p *os.Process) error { return p.Signal(syscall.SIGCONT) }
