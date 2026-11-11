package telemetry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseLevel(t *testing.T) {
	ok := map[string]slog.Level{
		"debug": slog.LevelDebug, "DEBUG": slog.LevelDebug,
		"": slog.LevelInfo, "info": slog.LevelInfo, " Info ": slog.LevelInfo,
		"warn": slog.LevelWarn, "warning": slog.LevelWarn,
		"error": slog.LevelError,
	}
	for in, want := range ok {
		got, err := ParseLevel(in)
		if err != nil || got != want {
			t.Errorf("ParseLevel(%q) = %v, %v; want %v, nil", in, got, err, want)
		}
	}
	// A typo in a flag or a stored setting must be loud, not silently info.
	for _, bad := range []string{"warn+2", "trace", "verbose", "4"} {
		if _, err := ParseLevel(bad); err == nil {
			t.Errorf("ParseLevel(%q): want an error, got nil", bad)
		}
	}
}

// TestLevelIsLiveSwitchable covers the reason the level lives in a LevelVar:
// an admin turning on debug from Settings must not have to restart the server
// they are trying to diagnose.
func TestLevelIsLiveSwitchable(t *testing.T) {
	var buf bytes.Buffer
	if _, err := Init(Options{Level: slog.LevelInfo, File: FileOff, Stderr: &buf}); err != nil {
		t.Fatal(err)
	}
	slog.Debug("first")
	if strings.Contains(buf.String(), "first") {
		t.Error("a debug record was emitted at info level")
	}
	SetLevel(slog.LevelDebug)
	slog.Debug("second")
	if !strings.Contains(buf.String(), "second") {
		t.Error("the level change did not take effect")
	}
	if Level() != slog.LevelDebug {
		t.Errorf("Level() = %v, want debug", Level())
	}
}

// TestInitWritesBothDestinations: stderr keeps `docker logs` and journald
// working, the file is what the dashboard can point at. Losing either one
// silently is the failure this guards.
func TestInitWritesBothDestinations(t *testing.T) {
	var buf bytes.Buffer
	dir := t.TempDir()
	closer, err := Init(Options{Level: slog.LevelInfo, DataDir: dir, Stderr: &buf})
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()

	want := filepath.Join(dir, DefaultFileName)
	if LogFile() != want {
		t.Errorf("LogFile() = %q, want %q", LogFile(), want)
	}
	slog.Info("hello", "k", "v")
	if !strings.Contains(buf.String(), "hello") {
		t.Error("nothing reached stderr")
	}
	b, err := os.ReadFile(want)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "hello") {
		t.Error("nothing reached the log file")
	}
}

func TestFileOffAndUnwritablePathAreNotFatal(t *testing.T) {
	var buf bytes.Buffer
	if _, err := Init(Options{File: FileOff, DataDir: t.TempDir(), Stderr: &buf}); err != nil {
		t.Fatalf("FileOff should not error: %v", err)
	}
	if LogFile() != "" {
		t.Errorf("LogFile() = %q, want empty with the file off", LogFile())
	}

	// A bad path must degrade to stderr and say so, not stop the server.
	buf.Reset()
	bad := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(bad, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(Options{File: filepath.Join(bad, "tidecomb.log"), Stderr: &buf}); err != nil {
		t.Fatalf("an unopenable log file must not be fatal: %v", err)
	}
	if !strings.Contains(buf.String(), "logging to file disabled") {
		t.Errorf("the failure should be reported on the destination that works, got: %s", buf.String())
	}
}

// TestReportRendersSignalFields: the event name is the join key across tiers,
// so it has to survive into the record along with the scoping fields.
func TestReportRendersSignalFields(t *testing.T) {
	var buf bytes.Buffer
	if _, err := Init(Options{Level: slog.LevelInfo, File: FileOff, Stderr: &buf}); err != nil {
		t.Fatal(err)
	}
	NewReporter(nil).Report(context.Background(), Signal{
		Event:   "write_torn",
		Library: "clips",
		FileID:  "abc123",
		Path:    "HC/4/x.mp4",
		Detail:  "ends 987 bytes early",
		Err:     errors.New("boom"),
	})
	out := buf.String()
	for _, want := range []string{"write_torn", "clips", "abc123", "HC/4/x.mp4", "987", "boom"} {
		if !strings.Contains(out, want) {
			t.Errorf("record is missing %q: %s", want, out)
		}
	}
	// A Signal carrying an error defaults to error level.
	if !strings.Contains(out, "level=ERROR") {
		t.Errorf("a Signal with an Err should log at error level: %s", out)
	}
	// Detail is the message, not a repeated attribute.
	if strings.Contains(out, `detail=`) {
		t.Errorf("detail should be the message, not also an attribute: %s", out)
	}
	// An empty field must not appear as an empty attribute.
	buf.Reset()
	NewReporter(nil).Report(context.Background(), Signal{Event: "scan_done", Level: slog.LevelInfo})
	if strings.Contains(buf.String(), "path=") || strings.Contains(buf.String(), "library=") {
		t.Errorf("empty fields should be omitted: %s", buf.String())
	}
}

// TestRotation is the bound doing its job: at most keep+1 files, the newest
// content in the live file, and no record split across a rotation.
func TestRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tidecomb.log")
	r, err := openRotator(path, 512, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	line := strings.Repeat("x", 100) + "\n"
	for i := 0; i < 40; i++ {
		if _, err := r.Write([]byte(fmt.Sprintf("%02d %s", i, line))); err != nil {
			t.Fatal(err)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) > 3 { // tidecomb.log + .1 + .2
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("keep=2 should bound the set at 3 files, got %v", names)
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > 512+int64(len(line))+3 {
			t.Errorf("%s is %d bytes, past the cap", e.Name(), info.Size())
		}
	}
	// The live file holds the most recent record, not an older rotation.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "39 ") {
		t.Error("the newest record is not in the live file")
	}
	// Records are whole: every line is a full one.
	for _, ln := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if len(ln) != len(line)+2 {
			t.Errorf("a record was split by rotation: %q", ln)
		}
	}
}

// TestRotatorResumesSize: a restart must not reset the budget, or a crash loop
// grows the file without bound.
func TestRotatorResumesSize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tidecomb.log")
	if err := os.WriteFile(path, bytes.Repeat([]byte("y"), 400), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := openRotator(path, 512, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.size != 400 {
		t.Fatalf("adopted size = %d, want 400", r.size)
	}
	if _, err := r.Write(bytes.Repeat([]byte("z"), 200)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Error("the pre-existing content should have been rotated, not appended past the cap")
	}
}

// recordingSink captures what the event tier is handed.
type recordingSink struct{ got []Signal }

func (r *recordingSink) Record(s Signal) { r.got = append(r.got, s) }

// TestReporterFeedsTheSinkOnlyNamedEvents: the empty Event is the line between
// a developer detail and something a user can act on, and the sink is what
// puts a row in front of the user.
func TestReporterFeedsTheSinkOnlyNamedEvents(t *testing.T) {
	if _, err := Init(Options{File: FileOff, Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	r := NewReporter(sink)

	r.Report(context.Background(), Signal{Event: EventWriteTorn, Library: "clips"})
	r.Report(context.Background(), Signal{Detail: "just a log line"})
	if len(sink.got) != 1 {
		t.Fatalf("sink received %d signals, want 1", len(sink.got))
	}
	if sink.got[0].Event != EventWriteTorn {
		t.Errorf("sink got %q, want %q", sink.got[0].Event, EventWriteTorn)
	}

	// A nil Reporter and a nil sink both log without recording, so no caller
	// has to branch on whether recording is on.
	var nilReporter *Reporter
	nilReporter.Report(context.Background(), Signal{Event: EventWriteTorn})
	NewReporter(nil).Report(context.Background(), Signal{Event: EventWriteTorn})
}
