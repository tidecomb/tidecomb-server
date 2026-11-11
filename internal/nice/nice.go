// Package nice runs the project's heavy helper processes at a lower
// scheduling priority.
//
// A media server is rarely the only thing on its machine, and the work this
// wraps is the least urgent thing it does: a bulk photo conversion or a
// perceptual-similarity scan runs for hours and nobody is waiting on any
// individual second of it. Left at normal priority they saturate every core
// and everything else on the box — including this server's own request
// handling — queues behind them. That is not hypothetical: a czkawka
// similarity scan did exactly that, and was fixed by hand with renice.
//
// Niceness is the right lever rather than running fewer workers, because it
// costs nothing when the machine is idle. A niced process still uses every
// core available; it simply yields the moment something else wants one. Cut
// the worker count instead and you give up throughput even when nothing is
// competing.
//
// This does not replace a hard cap. Where the operator needs a *ceiling*
// rather than a preference — a shared host, a noisy-neighbour concern — that
// belongs to the container's own cpu limit, which bounds everything rather
// than the processes this package happens to wrap.
package nice

import (
	"context"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
)

// DefaultLevel is the niceness applied unless configured otherwise. 10 is
// the conventional "background batch work" value: clearly deprioritized,
// but not so far down that the work starves on a busy machine.
const DefaultLevel = 10

// level is process-wide because it describes a policy for the machine, not
// a property of any one conversion. Configured once at startup and read per
// exec, so it is an atomic rather than a plain int.
var level atomic.Int32

func init() { level.Store(DefaultLevel) }

// SetLevel sets the niceness for subsequent helper processes. 0 (or less)
// disables the wrapper entirely and runs them at normal priority.
//
// Only positive values are meaningful: lowering a process's priority needs
// no privileges, while *raising* it requires CAP_SYS_NICE and would fail in
// the container, so a negative request is treated as "do not nice".
func SetLevel(n int) {
	if n < 0 {
		n = 0
	}
	level.Store(int32(n))
}

// Level reports the configured niceness.
func Level() int { return int(level.Load()) }

// available reports whether the nice(1) binary exists. Memoized: this is
// consulted once per exec'd file in a batch of thousands.
var available = sync.OnceValue(func() bool {
	_, err := exec.LookPath("nice")
	return err == nil
})

// CommandContext is exec.CommandContext with the configured niceness
// applied, falling back to a plain command when niceness is disabled or
// nice(1) is missing.
//
// nice(1) replaces itself with the target program (it execs rather than
// forks), so the child keeps a single PID: context cancellation, exit codes
// and CombinedOutput all behave exactly as they would without it.
func CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	return CommandContextAt(ctx, Level(), name, args...)
}

// CommandContextAt is CommandContext with an explicit niceness rather than
// the configured global default — for a caller whose own work should be
// deprioritized differently from everything else this package nices, e.g.
// a background queue relative to an interactive request it should yield
// to. n <= 0 disables nicing for this one command, the same as Level()
// being 0 does for CommandContext.
func CommandContextAt(ctx context.Context, n int, name string, args ...string) *exec.Cmd {
	if n <= 0 || !available() {
		return exec.CommandContext(ctx, name, args...)
	}
	return exec.CommandContext(ctx, "nice", append([]string{"-n", strconv.Itoa(n), name}, args...)...)
}

// MaxLevel is the most a POSIX nice value can deprioritize a process —
// "run only when nothing else wants the CPU."
const MaxLevel = 19

// BatchLevel reports the niceness a background pass over many files should
// use: more deprioritized than the configured default, which stays the
// level for an interactive one-off request.
//
// Additive rather than a fixed value, so it still means something on a
// machine where the operator has already tuned Level() away from
// DefaultLevel — a batch pass should always be the *least* urgent thing
// this process runs, not urgent relative to some level nobody set.
//
// If nicing is off entirely (Level() <= 0 — an operator's explicit "don't
// deprioritize anything"), batch stays un-niced too: overriding that
// instruction just for batch work would be surprising, not helpful.
func BatchLevel() int {
	n := Level()
	if n <= 0 {
		return 0
	}
	return min(n+9, MaxLevel)
}
