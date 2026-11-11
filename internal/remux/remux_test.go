package remux

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func requireFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
}

// synthClip writes a short, real h264 clip at path.
func synthClip(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=15:duration=1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
}

// TestRunLeavesOriginalUntouchedWhenFixupFails is the guarantee
// internal/thumbembed's Apply depends on (see its own Fixup closure's
// comment): a Fixup error must prevent the commit entirely, not just
// report an error after the fact. ffmpeg itself succeeds here — a plain
// -c copy remux, no reason for it to fail — so the only thing standing
// between "ffmpeg exited 0" and "the original was overwritten" is this
// contract. Found worth pinning down as its own test after a real bug:
// thumbembed used to run an equivalent check *after* Run returned,
// which is after the commit, so a "ffmpeg succeeded but produced the
// wrong thing" case (ffmpeg's mov muxer silently dropping a mapped
// stream) silently rewrote the original file while still reporting an
// error to the caller.
func TestRunLeavesOriginalUntouchedWhenFixupFails(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	synthClip(t, src)
	before, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	fixupErr := errors.New("fixup deliberately refuses to commit")
	err = Run(context.Background(), Spec{
		Src:    src,
		Label:  "test",
		Prefix: "remuxtest",
		Args:   []string{"-c", "copy"},
		Fixup: func(tmp string) error {
			// The temp must exist and be a real, playable remux at this
			// point — Fixup runs against ffmpeg's actual output, not a
			// placeholder — before this refuses to let it land.
			if fi, statErr := os.Stat(tmp); statErr != nil || fi.Size() == 0 {
				t.Errorf("Fixup's tmp %q is missing or empty: %v", tmp, statErr)
			}
			return fixupErr
		},
	})
	if !errors.Is(err, fixupErr) {
		t.Fatalf("Run error = %v, want it to wrap the Fixup error", err)
	}

	after, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("the original file must be byte-for-byte untouched when Fixup refuses the commit")
	}

	// No temp left behind either — Run's own deferred cleanup, checked
	// because a stray dot-prefixed temp is exactly the kind of thing a
	// scan would otherwise never notice.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "clip.mp4" {
			t.Errorf("leftover file after a refused commit: %s", e.Name())
		}
	}
}

// TestRunCommitsWhenFixupSucceeds is the other half: Fixup returning nil
// must still let a real remux land, so the test above is verifying a
// refusal and not something that never commits at all.
func TestRunCommitsWhenFixupSucceeds(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	synthClip(t, src)
	before, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	fixupRan := false
	if err := Run(context.Background(), Spec{
		Src:    src,
		Label:  "test",
		Prefix: "remuxtest",
		Args:   []string{"-c", "copy", "-movflags", "+faststart"},
		Fixup: func(tmp string) error {
			fixupRan = true
			return nil
		},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !fixupRan {
		t.Error("Fixup never ran")
	}

	after, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	// +faststart changes the byte layout even though the content is the
	// same, so a real commit landed rather than the pre-remux bytes
	// simply being left alone by coincidence.
	if string(before) == string(after) {
		t.Error("expected the remux (with +faststart) to actually change the file's bytes")
	}
}

// TestRunPlacesSrcArgsBeforeTheInput is SrcArgs' whole reason to exist
// (see its own doc comment on Spec): "-ss" must land before "-i" to be
// treated as an input-side seek rather than an output-side packet filter,
// and only Run's own arg assembly can guarantee that ordering — a caller
// cannot express it through Args. Proven here by actually seeking with it:
// a 4s clip cut from 3s in via SrcArgs alone (Args carries no "-ss" or
// "-to" at all) must produce an output shorter than the source.
func TestRunPlacesSrcArgsBeforeTheInput(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=10:duration=4",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
	dst := filepath.Join(dir, "cut.mp4")
	if err := Run(context.Background(), Spec{
		Src: src, Dst: dst, Label: "test", Prefix: "remuxtest",
		SrcArgs: []string{"-ss", "3"},
		Args:    []string{"-c", "copy"},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	out, err := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "format=duration", "-of", "csv=p=0", dst).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	got, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		t.Fatalf("parsing duration %q: %v", out, err)
	}
	if got > 1.5 {
		t.Errorf("duration = %.3fs, want well under the source's 4s — SrcArgs' -ss did not seek, "+
			"which means it landed after -i rather than before it", got)
	}
}

// TestRunReportsProgressBeforeExit is job-queue item stage 2's core claim:
// OnProgress must fire while ffmpeg is still running, not only once,
// bundled, when it exits — which is exactly what CombinedOutput()'s
// buffering used to make impossible. Checking only the final progress
// value would pass against that old behaviour too, so this instead proves
// spacing: SrcArgs' "-re" throttles ffmpeg to read the clip at its own
// native rate, so a 2s clip takes roughly 2s of wall time to encode, long
// enough that "all callbacks landed in a last-instant burst" and
// "callbacks arrived throughout" are actually distinguishable.
func TestRunReportsProgressBeforeExit(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25:duration=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
	dst := filepath.Join(dir, "out.mp4")

	var mu sync.Mutex
	var arrivals []time.Duration
	var lines []string
	start := time.Now()
	err := Run(context.Background(), Spec{
		Src: src, Dst: dst, Label: "test", Prefix: "remuxtest",
		// "-re" throttles the read; "-c copy" (not a re-encode) is what
		// makes ffmpeg advance out_time_us promptly and repeatedly rather
		// than sitting at N/A while an encoder's own frame lookahead
		// buffers — a real quirk hit while writing this test, and beside
		// the point it exists to prove.
		SrcArgs: []string{"-re"},
		Args:    []string{"-c", "copy"},
		OnProgress: func(sec float64) {
			mu.Lock()
			arrivals = append(arrivals, time.Since(start))
			mu.Unlock()
		},
		OnOutput: func(line string) {
			mu.Lock()
			lines = append(lines, line)
			mu.Unlock()
		},
	})
	total := time.Since(start)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(arrivals) < 2 {
		t.Fatalf("got %d OnProgress callbacks over a %v run, want at least 2 spread across it", len(arrivals), total)
	}
	if arrivals[0] > total/2 {
		t.Errorf("first OnProgress callback arrived at %v of a %v run — wanted well under half, "+
			"proving progress arrived while ffmpeg was still running rather than all at once at exit "+
			"(the old CombinedOutput() behaviour this replaces)", arrivals[0], total)
	}
	// A clean run should print nothing under -v error; asserting that
	// keeps OnOutput's own wiring honest without needing a failure just
	// to exercise it here too.
	if len(lines) != 0 {
		t.Errorf("OnOutput got %d lines from a successful -v error run, want 0: %v", len(lines), lines)
	}
}

// TestRunFailureErrorTextUnchanged is stage 2's other explicit warning: the
// failure-path error string must keep CombinedOutput()'s old shape, since
// every caller's error text flows into library_events and telemetry.
// Proven by driving ffmpeg to the same failure two ways — once directly,
// once through Run — and requiring the tail of Run's error to be exactly
// what ffmpeg itself wrote to stderr.
func TestRunFailureErrorTextUnchanged(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	synthClip(t, src)

	// An unrecognized option is what ffmpeg refuses before it ever opens an
	// output file, so its diagnostic text names neither an output path nor
	// an object pointer — both of which would legitimately differ between
	// the two runs below (a different temp name, a different address) and
	// make a byte-for-byte comparison meaningless.
	badArgs := []string{"-not_a_real_flag", "x"}

	rawArgs := []string{"-v", "error", "-y", "-i", src}
	rawArgs = append(rawArgs, badArgs...)
	rawArgs = append(rawArgs, "-f", "mp4", filepath.Join(dir, "raw-throwaway.mp4"))
	rawOut, rawErr := exec.Command("ffmpeg", rawArgs...).CombinedOutput()
	if rawErr == nil {
		t.Fatal("expected the bad codec name to fail ffmpeg directly — test fixture is not exercising the failure path")
	}
	wantTail := strings.TrimSpace(string(rawOut))
	if wantTail == "" {
		t.Fatal("ffmpeg produced no diagnostic text for the bad codec name")
	}

	err := Run(context.Background(), Spec{
		Src: src, Dst: filepath.Join(dir, "out.mp4"), Label: "test", Prefix: "remuxtest",
		Args: badArgs,
	})
	if err == nil {
		t.Fatal("Run: expected an error from the bad codec name")
	}
	if !strings.HasSuffix(err.Error(), wantTail) {
		t.Errorf("Run error = %q\nwant it to end with ffmpeg's own raw diagnostic %q — "+
			"the error text's shape must not change from what CombinedOutput() used to produce",
			err.Error(), wantTail)
	}
	if wantPrefix := "ffmpeg test remux failed: "; !strings.HasPrefix(err.Error(), wantPrefix) {
		t.Errorf("Run error = %q, want it to start with %q", err.Error(), wantPrefix)
	}
}
