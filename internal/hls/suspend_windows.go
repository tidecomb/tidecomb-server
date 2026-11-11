//go:build windows

package hls

import (
	"errors"
	"os"
)

// errNoSuspend reports that this platform cannot freeze a running process.
//
// Windows has no SIGSTOP, and its actual equivalent (suspending every
// thread, or NtSuspendProcess) is not reachable from the standard library.
// The session treats the failure as a fall-back rather than an error: it
// stops the producer outright instead, and the next request past the
// window restarts it — the same restart a seek already takes, so the code
// path is one the tests exercise on every platform. The cost is a brief
// re-seek roughly every window rather than a free thaw, which is a
// throughput matter, not a correctness one. The disk bound is identical
// either way, because it comes from pruning around the playhead.
var errNoSuspend = errors.New("hls: cannot suspend a process on this platform")

func suspend(*os.Process) error { return errNoSuspend }
func resume(*os.Process) error  { return errNoSuspend }
