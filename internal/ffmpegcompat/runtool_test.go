package ffmpegcompat

import (
	"strings"
	"testing"
	"time"
)

// A tool that never exits must fail fast and say what it was running, not stall
// the binary until go test's own limit.
func TestRunToolTimesOut(t *testing.T) {
	old := toolTimeout
	toolTimeout = 300 * time.Millisecond
	defer func() { toolTimeout = old }()

	start := time.Now()
	out, err := runTool(true, "sh", "-c", "echo started; sleep 30")
	if err == nil {
		t.Fatal("a tool that outlived the bound returned no error")
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("took %v to give up", time.Since(start))
	}
	for _, want := range []string{"did not finish", "sleep 30", "started"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if !strings.Contains(string(out), "started") {
		t.Errorf("output so far lost: %q", out)
	}
}

func TestRunToolReturnsOutput(t *testing.T) {
	out, err := runTool(false, "sh", "-c", "echo out; echo err >&2")
	if err != nil || strings.TrimSpace(string(out)) != "out" {
		t.Fatalf("stdout only: %q, %v", out, err)
	}
	out, err = runTool(true, "sh", "-c", "echo out; echo err >&2")
	if err != nil || !strings.Contains(string(out), "err") {
		t.Fatalf("combined: %q, %v", out, err)
	}
}
