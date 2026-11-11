package nice

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestDefaultIsNiced(t *testing.T) {
	if Level() != DefaultLevel {
		t.Fatalf("Level() = %d, want the default %d", Level(), DefaultLevel)
	}
}

func TestSetLevel(t *testing.T) {
	t.Cleanup(func() { SetLevel(DefaultLevel) })

	SetLevel(15)
	if Level() != 15 {
		t.Errorf("Level() = %d, want 15", Level())
	}
	// Raising priority needs CAP_SYS_NICE and would simply fail in a
	// container, so a negative request means "do not nice" rather than
	// "try to go faster".
	SetLevel(-5)
	if Level() != 0 {
		t.Errorf("Level() = %d after SetLevel(-5), want 0", Level())
	}
}

// The wrapper has to be transparent: same exit status, same output, same
// context cancellation, because every caller reads the tool's own stderr to
// build its error messages.
func TestCommandContextRunsTheTarget(t *testing.T) {
	t.Cleanup(func() { SetLevel(DefaultLevel) })
	ctx := context.Background()

	for _, lvl := range []int{0, 10} {
		SetLevel(lvl)
		out, err := CommandContext(ctx, "echo", "hello").Output()
		if err != nil {
			t.Fatalf("level %d: %v", lvl, err)
		}
		if strings.TrimSpace(string(out)) != "hello" {
			t.Errorf("level %d: output = %q", lvl, out)
		}
		// A failing command still reports its own exit status through the
		// wrapper, not nice(1)'s.
		if err := CommandContext(ctx, "false").Run(); err == nil {
			t.Errorf("level %d: expected a non-zero exit to surface", lvl)
		}
	}
}

// Niceness disabled must produce a plain command, and enabled must actually
// route through nice(1) where it exists.
func TestCommandContextWrapping(t *testing.T) {
	t.Cleanup(func() { SetLevel(DefaultLevel) })
	ctx := context.Background()

	SetLevel(0)
	if got := CommandContext(ctx, "vips", "copy").Args[0]; got != "vips" {
		t.Errorf("disabled: args[0] = %q, want the target itself", got)
	}
	SetLevel(10)
	args := CommandContext(ctx, "vips", "copy").Args
	if _, err := exec.LookPath("nice"); err != nil {
		t.Skip("no nice(1) here; wrapping correctly falls back")
	}
	want := []string{"nice", "-n", "10", "vips", "copy"}
	if len(args) != len(want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("args = %v, want %v", args, want)
		}
	}
}
