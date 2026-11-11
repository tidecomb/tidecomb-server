package hls

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// runawayProducer replaces the real ffmpeg with a shell loop that writes
// segment files as fast as it can and records every index it produced.
//
// The point of the stand-in is that the throttle has to hold back a
// producer that outruns the viewer, and a real encoder only does that
// sometimes and slowly. This one always does, immediately, so the test is
// both fast and unambiguous — and it needs no ffmpeg to prove a property
// that has nothing to do with encoding.
func runawayProducer(t *testing.T, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in producer is a shell loop; the throttle it exercises is a no-op here anyway")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	const script = `n=$SEGSTART
while :; do
  printf seg > "$SEGDIR/$n.ts.tmp"
  mv "$SEGDIR/$n.ts.tmp" "$SEGDIR/$n.ts"
  echo "$n" >> "$SEGLOG"
  n=$((n+1))
  sleep 0.01
done`
	prev := command
	command = func(ctx context.Context, o Options, n int) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		cmd.Env = append(os.Environ(),
			"SEGDIR="+o.Dir, "SEGLOG="+log, "SEGSTART="+strconv.Itoa(n))
		return cmd
	}
	t.Cleanup(func() { command = prev })
}

// produced reads the indexes the stand-in producer wrote, highest first.
func produced(t *testing.T, log string) []int {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		return nil
	}
	var out []int
	for _, line := range strings.Fields(string(b)) {
		n, err := strconv.Atoi(line)
		if err == nil {
			out = append(out, n)
		}
	}
	return out
}

func maxOf(ns []int) int {
	m := -1
	for _, n := range ns {
		if n > m {
			m = n
		}
	}
	return m
}

// segmentFiles counts the segments currently on disk.
func segmentFiles(t *testing.T, dir string) int {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range ents {
		if _, ok := segmentIndex(e.Name()); ok {
			n++
		}
	}
	return n
}

// windowSize is the most segments that may ever be on disk at once.
const windowSize = segmentsAhead + segmentsBehind + 2

// TestThrottleStopsAProducerRunningAhead is the CPU half of the bound: a
// producer that outpaces the viewer must be held still, not left to encode
// the rest of the film into a directory that is then swept behind it.
func TestThrottleStopsAProducerRunningAhead(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "produced.log")
	runawayProducer(t, log)

	// 4000 seconds: a thousand segments, so nothing here is bounded by
	// running out of file.
	s, err := New(context.Background(), Options{
		Src: "film.mkv", Dir: filepath.Join(dir, "sess"), Duration: 4000,
		Plan: PlanFor("h264", "aac"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, err := s.Segment(context.Background(), 0); err != nil {
		t.Fatalf("segment 0: %v", err)
	}
	// Left alone, the stand-in makes ~100 segments a second. The viewer
	// never asks for another, so the window must stop it near the start.
	time.Sleep(2 * time.Second)

	made := produced(t, log)
	if got := maxOf(made); got > segmentsAhead+4 {
		t.Errorf("producer ran to segment %d with the playhead at 0; the throttle did not hold it "+
			"(it made %d segments)", got, len(made))
	}
	if got := segmentFiles(t, filepath.Join(dir, "sess")); got > windowSize {
		t.Errorf("%d segments on disk, want at most %d", got, windowSize)
	}
}

// TestPlayheadDragsTheWindowForward checks the other direction: as the
// viewer advances, production is released and old segments are swept.
func TestPlayheadDragsTheWindowForward(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "produced.log")
	runawayProducer(t, log)
	sess := filepath.Join(dir, "sess")

	s, err := New(context.Background(), Options{
		Src: "film.mkv", Dir: sess, Duration: 4000, Plan: PlanFor("h264", "aac"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	peak := 0
	for n := 0; n < 40; n++ {
		if _, err := s.Segment(context.Background(), n); err != nil {
			t.Fatalf("segment %d: %v", n, err)
		}
		if got := segmentFiles(t, sess); got > peak {
			peak = got
		}
	}
	if peak > windowSize {
		t.Errorf("peak %d segments on disk over 40 segments of playback, want at most %d", peak, windowSize)
	}
	// Everything well behind the playhead is gone, so the session's cost
	// did not grow with how much was watched.
	if _, err := os.Stat(filepath.Join(sess, "0.ts")); err == nil {
		t.Error("segment 0 survived 40 segments of playback")
	}
	// And the producer was never restarted: sequential playback stays on
	// one process, so the log has no repeated indexes.
	seen := map[int]bool{}
	for _, n := range produced(t, log) {
		if seen[n] {
			t.Fatalf("segment %d was produced twice; sequential playback should not restart the producer", n)
		}
		seen[n] = true
	}
}

// TestSeekRestartsProductionAtThePoint is the property segmentation was
// chosen for: a jump anywhere in the file costs one producer restart, not
// a wait for production to grind there.
func TestSeekRestartsProductionAtThePoint(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "produced.log")
	runawayProducer(t, log)
	sess := filepath.Join(dir, "sess")

	s, err := New(context.Background(), Options{
		Src: "film.mkv", Dir: sess, Duration: 4000, Plan: PlanFor("h264", "aac"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, err := s.Segment(context.Background(), 0); err != nil {
		t.Fatalf("segment 0: %v", err)
	}
	start := time.Now()
	got, err := s.Segment(context.Background(), 600) // 40 minutes in
	if err != nil {
		t.Fatalf("seeking to segment 600: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("a seek took %s; production was waited for rather than restarted", elapsed)
	}
	if want := filepath.Join(sess, "600.ts"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if _, err := os.Stat(got); err != nil {
		t.Errorf("segment 600 was not produced: %v", err)
	}
	// The seek did not walk there: nothing between 5 and 600 was made.
	for _, n := range produced(t, log) {
		if n > segmentsAhead+4 && n < 600 {
			t.Fatalf("producing segment 600 also produced %d; the seek walked the file", n)
		}
	}
	if got := segmentFiles(t, sess); got > windowSize {
		t.Errorf("%d segments on disk after a seek, want at most %d", got, windowSize)
	}
}

// TestSeekBackwardsAfterPruning covers the case a low-water mark would get
// wrong: seeking back to a segment that was produced and then swept.
func TestSeekBackwardsAfterPruning(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "produced.log")
	runawayProducer(t, log)
	sess := filepath.Join(dir, "sess")

	s, err := New(context.Background(), Options{
		Src: "film.mkv", Dir: sess, Duration: 4000, Plan: PlanFor("h264", "aac"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for n := 0; n < 30; n++ {
		if _, err := s.Segment(context.Background(), n); err != nil {
			t.Fatalf("segment %d: %v", n, err)
		}
	}
	if _, err := os.Stat(filepath.Join(sess, "1.ts")); err == nil {
		t.Fatal("test precondition: segment 1 should have been swept by now")
	}
	if _, err := s.Segment(context.Background(), 1); err != nil {
		t.Fatalf("seeking back to a swept segment: %v", err)
	}
	if got := segmentFiles(t, sess); got > windowSize {
		t.Errorf("%d segments on disk after seeking backwards, want at most %d", got, windowSize)
	}
}

func TestSegmentOutOfRange(t *testing.T) {
	dir := t.TempDir()
	s, err := New(context.Background(), Options{
		Src: "film.mkv", Dir: filepath.Join(dir, "sess"), Duration: 40, Plan: PlanFor("h264", "aac"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if s.Segments() != 10 {
		t.Fatalf("Segments() = %d, want 10", s.Segments())
	}
	for _, n := range []int{-1, 10, 5000} {
		if _, err := s.Segment(context.Background(), n); err == nil {
			t.Errorf("segment %d: want an error", n)
		}
	}
}

// TestCloseStopsTheProducerAndRemovesEverything is what makes a session
// leave no trace once the viewer navigates away.
func TestCloseStopsTheProducerAndRemovesEverything(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "produced.log")
	runawayProducer(t, log)
	sess := filepath.Join(dir, "sess")

	s, err := New(context.Background(), Options{
		Src: "film.mkv", Dir: sess, Duration: 4000, Plan: PlanFor("h264", "aac"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Segment(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(sess); !os.IsNotExist(err) {
		t.Errorf("session directory survived Close: %v", err)
	}
	// The producer is gone, not merely detached: nothing more is written.
	before := len(produced(t, log))
	time.Sleep(300 * time.Millisecond)
	if after := len(produced(t, log)); after != before {
		t.Errorf("producer kept running after Close (%d -> %d segments)", before, after)
	}
	if err := s.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if _, err := s.Segment(context.Background(), 0); err != ErrClosed {
		t.Errorf("Segment after Close = %v, want ErrClosed", err)
	}
}

// TestSegmentRespectsRequestCancellation keeps a viewer who navigates away
// mid-load from pinning a goroutine for the whole segment budget.
func TestSegmentRespectsRequestCancellation(t *testing.T) {
	dir := t.TempDir()
	prev := command
	// A producer that starts and then does nothing at all, so the request
	// can only end by being cancelled.
	command = func(ctx context.Context, o Options, n int) *exec.Cmd {
		return exec.CommandContext(ctx, "sleep", "60")
	}
	t.Cleanup(func() { command = prev })
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("sleep not available")
	}

	s, err := New(context.Background(), Options{
		Src: "film.mkv", Dir: filepath.Join(dir, "sess"), Duration: 4000,
		Plan: PlanFor("h264", "aac"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := s.Segment(ctx, 0); err == nil {
		t.Fatal("want an error once the request is abandoned")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("waited %s after the request was abandoned", elapsed)
	}
}
