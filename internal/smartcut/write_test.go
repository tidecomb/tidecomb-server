package smartcut

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/keyframes"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

func requireTools(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
}

// synthFixture builds a variable-GOP h264/aac MP4 the same way the video
// cutter item's own stage 2/3 fixtures do (video cutter item finding 1: a
// clip with irregular keyframe spacing, not an evenly-spaced one that
// could hide a boundary-selection bug).
func synthFixture(t *testing.T, dir, name string, durationSec int, forcedKF string) string {
	t.Helper()
	src := filepath.Join(dir, name)
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25:duration="+strconv.Itoa(durationSec),
		"-f", "lavfi", "-i", "sine=frequency=440:duration="+strconv.Itoa(durationSec),
		"-force_key_frames", forcedKF,
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing fixture: %v: %s", err, out)
	}
	return src
}

// synthHEVCFixture mirrors synthFixture but encodes HEVC instead of H.264,
// with x265's default open-GOP keyframes — the shape that reproduces the
// real corruption this package found against real iPhone footage (see
// TestWriteHEVCFallsBackOnUnsafeSplice). x265's default keyframe is a CRA
// with associated RASL leading pictures, matching what Apple's own camera
// encoder produces; extraArgs lets a caller override that (see
// synthHEVCClosedGOPFixture) to build the other real shape this package
// found in the wild.
func synthHEVCFixture(t *testing.T, dir, name string, durationSec int, forcedKF string, extraArgs ...string) string {
	t.Helper()
	src := filepath.Join(dir, name)
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25:duration=" + strconv.Itoa(durationSec),
		"-f", "lavfi", "-i", "sine=frequency=440:duration=" + strconv.Itoa(durationSec),
		"-force_key_frames", forcedKF,
		"-c:v", "libx265", "-preset", "veryfast", "-crf", "20", "-pix_fmt", "yuv420p", "-tag:v", "hvc1"}
	args = append(args, extraArgs...)
	args = append(args, "-c:a", "aac", "-shortest", src)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Skipf("synthesizing HEVC fixture: %v: %s", err, out)
	}
	return src
}

// synthHEVCClosedGOPFixture builds the *other* real HEVC shape this
// package found in the wild — measured directly against a real
// Shotcut/HandBrake-style export, not iPhone footage: closed-GOP
// keyframes (x265's own "-x265-params no-open-gop=1", which encodes true
// IDR frames rather than CRA-with-RASL) splice cleanly, unlike
// synthHEVCFixture's default open-GOP shape.
func synthHEVCClosedGOPFixture(t *testing.T, dir, name string, durationSec int, forcedKF string) string {
	t.Helper()
	return synthHEVCFixture(t, dir, name, durationSec, forcedKF, "-x265-params", "no-open-gop=1")
}

// decodeWarnings decodes path's video and returns ffmpeg's own stderr —
// the same technique used to discover this package's real HEVC concat bug
// (a corrupt result still reports a perfectly plausible container; only a
// real decode surfaces "Could not find ref with POC" and its kin).
func decodeWarnings(t *testing.T, path string) string {
	t.Helper()
	out, _ := exec.Command("ffmpeg", "-v", "warning", "-i", path, "-an", "-f", "null", "-").CombinedOutput()
	return string(out)
}

// TestWriteHEVCOpenGOPSplices: x265's default open-GOP keyframes carry
// leading (RASL) pictures that reference frames before them. The copied
// middle drops its first keyframe's leading packets, so the splice onto a
// re-encoded head decodes cleanly and the middle stays a true lossless
// copy. This fixture used to fail verification and fall back to
// re-encoding the whole range.
func TestWriteHEVCOpenGOPSplices(t *testing.T) {
	requireTools(t)
	dir := t.TempDir()
	src := synthHEVCFixture(t, dir, "clip.mp4", 12, "0,1.52,3.0,3.2,6.0,9.52")

	kf, err := keyframes.Index(context.Background(), src, keyframes.Window{})
	if err != nil {
		t.Fatalf("keyframes.Index: %v", err)
	}
	r := videocut.Range{Start: 2.0, End: 8.0}
	dst := filepath.Join(dir, "cut.mp4")
	plan, err := Write(context.Background(), src, dst, r, testProfile, nil, WriteOptions{})
	if err != nil {
		t.Fatalf("Write: %v (keyframes %v)", err, kf)
	}
	if !plan.HeadEncode || !plan.TailEncode || plan.WholeEncode {
		t.Fatalf("want head/middle/tail; got %+v", plan)
	}
	warnings := decodeWarnings(t, dst)
	for _, marker := range corruptionMarkers {
		if strings.Contains(warnings, marker) {
			t.Errorf("result shows corruption marker %q — decoder output:\n%s", marker, warnings)
		}
	}
	// Every frame of the range, exactly once: the fixture is 25fps.
	if n, want := videoFrameCount(t, dst), int((r.End-r.Start)*25+0.5); n != want {
		t.Errorf("result has %d video frames, want %d", n, want)
	}
	got := decodedFrameHashes(t, dst, plan.MiddleStart-r.Start, plan.MiddleEnd-r.Start)
	want := decodedFrameHashes(t, src, plan.MiddleStart, plan.MiddleEnd)
	if len(got) == 0 || len(got) != len(want) {
		t.Fatalf("middle span: %d frames, want %d; plan %+v", len(got), len(want), plan)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("middle frame %d differs from the source's: the copy must be lossless", i)
		}
	}
}

// TestWriteHEVCClosedGOPKeepsConcat is the counterpart to
// TestWriteHEVCFallsBackOnUnsafeSplice: a closed-GOP HEVC source (real
// IDR keyframes, no RASL leading pictures — the shape a real
// Shotcut/HandBrake-style export was measured to use) must keep the real
// concat/copied-middle plan rather than being punished for a corruption
// class it cannot produce. Pinning this is what keeps a future change
// from "fixing" the HEVC finding by reintroducing a blanket per-codec
// refusal — the whole point of the fallback design is that this case
// still gets the lossless middle.
func TestWriteHEVCClosedGOPKeepsConcat(t *testing.T) {
	requireTools(t)
	dir := t.TempDir()
	src := synthHEVCClosedGOPFixture(t, dir, "clip.mp4", 12, "0,1.52,3.0,3.2,6.0,9.52")

	kf, err := keyframes.Index(context.Background(), src, keyframes.Window{})
	if err != nil {
		t.Fatalf("keyframes.Index: %v", err)
	}
	r := videocut.Range{Start: 2.0, End: 8.0}
	if p := PlanCut(r, kf); !p.HeadEncode || !p.TailEncode || p.WholeEncode {
		t.Fatalf("test range must be a real head/middle/tail candidate per PlanCut alone: %+v", p)
	}

	dst := filepath.Join(dir, "cut.mp4")
	profile := encodeprofile.Profile{Name: "t", Codec: encodeprofile.CodecH265,
		CRF: 22, AudioBitrate: encodeprofile.AudioBitrate128}
	plan, err := Write(context.Background(), src, dst, r, profile, nil, WriteOptions{})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if plan.WholeEncode || !plan.HeadEncode || !plan.TailEncode {
		t.Errorf("a closed-GOP HEVC source must keep the real head/middle/tail plan, not fall back; got %+v", plan)
	}

	warnings := decodeWarnings(t, dst)
	for _, marker := range corruptionMarkers {
		if strings.Contains(warnings, marker) {
			t.Errorf("result shows corruption marker %q — decoder output:\n%s", marker, warnings)
		}
	}

	// The middle span is a pure stream copy exactly like the H.264 case —
	// prove it is genuinely lossless here too, not just corruption-free.
	// Compared as a prefix, not an exact frame-count match, for the same
	// reason TestWriteHeadMiddleTail's own comment gives: the assembled
	// result's end can run a little past the requested boundary (this
	// package's own accepted seam slop), which must not be mistaken for a
	// content mismatch in the frames both sides actually share.
	gotFrames := decodedFrameHashes(t, dst, plan.MiddleStart-r.Start, plan.MiddleEnd-r.Start)
	wantFrames := decodedFrameHashes(t, src, plan.MiddleStart, plan.MiddleEnd)
	if len(gotFrames) == 0 || len(wantFrames) == 0 {
		t.Fatalf("expected real frames in the middle span; got %d vs %d", len(gotFrames), len(wantFrames))
	}
	n := len(wantFrames)
	if len(gotFrames) < n {
		n = len(gotFrames)
	}
	mismatches := 0
	for i := 0; i < n; i++ {
		if gotFrames[i] != wantFrames[i] {
			mismatches++
		}
	}
	if mismatches > 0 {
		t.Errorf("%d/%d middle-span frames differ from the source's own — the copied span must be byte-identical", mismatches, n)
	}
}

func probeStreamLines(t *testing.T, path string) []string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "stream=codec_type,codec_name", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe codecs: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

// decodedFrameHashes mirrors internal/videocut's own test helper of the
// same name — a per-frame content proof unaffected by whatever pts labels
// a muxer chooses to write.
func decodedFrameHashes(t *testing.T, path string, start, end float64) []string {
	t.Helper()
	args := []string{"-v", "error", "-i", path}
	if end > start {
		args = append(args, "-ss", strconv.FormatFloat(start, 'f', -1, 64),
			"-to", strconv.FormatFloat(end, 'f', -1, 64))
	}
	args = append(args, "-an", "-c:v", "rawvideo", "-f", "framemd5", "-")
	out, err := exec.Command("ffmpeg", args...).Output()
	if err != nil {
		t.Fatalf("ffmpeg framemd5 of %s: %v", path, err)
	}
	var hashes []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		hashes = append(hashes, fields[len(fields)-1])
	}
	return hashes
}

func boxOffset(t *testing.T, path, want string) int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var off int64
	for off+8 <= int64(len(data)) {
		size := int64(uint32(data[off])<<24 | uint32(data[off+1])<<16 | uint32(data[off+2])<<8 | uint32(data[off+3]))
		typ := string(data[off+4 : off+8])
		if typ == want {
			return off
		}
		if size < 8 {
			break
		}
		off += size
	}
	return -1
}

// scratchLeftBehind reports any ".tcsmartcut-" file still sitting in dir —
// Write's own scratch cleanup must never leave one, or an ordinary crash-
// free run would grow the library with debris no maintenance sweep is
// needed to catch (it is dot-prefixed and registered there purely for the
// crash case — see remux.TempPrefixes' own doc comment).
func scratchLeftBehind(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tcsmartcut-") {
			left = append(left, e.Name())
		}
	}
	return left
}

var testProfile = encodeprofile.Profile{
	Name: "test", Codec: encodeprofile.CodecH264,
	CRF: 22, AudioBitrate: encodeprofile.AudioBitrate128,
}

// TestWriteHeadMiddleTail is the full happy path: Start and End both land
// off-keyframe with real keyframes between them, so Write must produce all
// three segments and join them. The middle span is proven frame-identical
// to the source (it is a pure stream copy); the whole result's duration
// and frame count are proven close to the request; nothing is left behind.
func TestWriteHeadMiddleTail(t *testing.T) {
	requireTools(t)
	dir := t.TempDir()
	src := synthFixture(t, dir, "clip.mp4", 12, "0,1.52,3.0,3.2,6.0,9.52")

	kf, err := keyframes.Index(context.Background(), src, keyframes.Window{})
	if err != nil {
		t.Fatalf("keyframes.Index: %v", err)
	}
	if len(kf) < 4 {
		t.Fatalf("fixture did not produce enough keyframes: %v", kf)
	}

	// Deliberately off-keyframe at both ends, per decision 2's own
	// reasoning: a mark may land anywhere.
	start := 2.0 // between the forced keyframes at 1.52 and 3.0
	end := 8.0   // between the forced keyframes at 6.0 and 9.52
	r := videocut.Range{Start: start, End: end}
	plan := PlanCut(r, kf)
	if !plan.HeadEncode || !plan.TailEncode || plan.WholeEncode {
		t.Fatalf("test range must exercise all three segments; got plan %+v against keyframes %v", plan, kf)
	}

	dst := filepath.Join(dir, "cut.mp4")
	gotPlan, err := Write(context.Background(), src, dst, r, testProfile, nil, WriteOptions{})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if gotPlan != plan {
		t.Errorf("Write's returned plan %+v != PlanCut's own %+v", gotPlan, plan)
	}

	if left := scratchLeftBehind(t, dir); len(left) > 0 {
		t.Errorf("scratch files left behind: %v", left)
	}

	tech, err := mediainfo.Probe(dst)
	if err != nil {
		t.Fatalf("probing result: %v", err)
	}
	wantDuration := end - start
	if d := tech.Duration - wantDuration; d > durationTolerance || d < -durationTolerance {
		t.Errorf("result duration = %.3f, want close to %.3f", tech.Duration, wantDuration)
	}
	if tech.VideoCodec != "h264" {
		t.Errorf("result video codec = %q, want h264 (must match the source's own — concat's own requirement)", tech.VideoCodec)
	}
	if tech.AudioCodec == "" {
		t.Error("result lost its audio stream")
	}

	// The middle span is a pure stream copy: at its own offset within the
	// output timeline, it must be byte-for-byte the same decoded content
	// as the source at [MiddleStart, MiddleEnd) — the one part of this
	// result that has no excuse to differ at all.
	outMidStart := plan.MiddleStart - start
	outMidEnd := plan.MiddleEnd - start
	gotFrames := decodedFrameHashes(t, dst, outMidStart, outMidEnd)
	wantFrames := decodedFrameHashes(t, src, plan.MiddleStart, plan.MiddleEnd)
	if len(gotFrames) == 0 || len(wantFrames) == 0 {
		t.Fatalf("expected real frames in the middle span; got %d vs %d", len(gotFrames), len(wantFrames))
	}
	n := len(wantFrames)
	if len(gotFrames) < n {
		n = len(gotFrames)
	}
	mismatches := 0
	for i := 0; i < n; i++ {
		if gotFrames[i] != wantFrames[i] {
			mismatches++
		}
	}
	if mismatches > 0 {
		t.Errorf("%d/%d middle-span frames differ from the source's own — the copied span must be byte-identical", mismatches, n)
	}

	if moov, mdat := boxOffset(t, dst, "moov"), boxOffset(t, dst, "mdat"); moov > mdat {
		t.Errorf("moov (@%d) is after mdat (@%d); output is not faststart", moov, mdat)
	}
}

// TestWriteAlreadyKeyframeAligned confirms Write delegates straight to
// videocut.Write (and none of this package's own ffmpeg machinery runs at
// all) when Start and End already land on real keyframes — a smart cut is
// a strict superset of the plain lossless one, never a slower second path
// for the case that cutter already handles.
func TestWriteAlreadyKeyframeAligned(t *testing.T) {
	requireTools(t)
	dir := t.TempDir()
	src := synthFixture(t, dir, "clip.mp4", 10, "0,1.5,3.0,7.0,7.5")

	kf, err := keyframes.Index(context.Background(), src, keyframes.Window{})
	if err != nil {
		t.Fatalf("keyframes.Index: %v", err)
	}
	if len(kf) < 4 {
		t.Fatalf("fixture did not produce enough keyframes: %v", kf)
	}
	r := videocut.Range{Start: kf[1], End: kf[3]}
	if p := PlanCut(r, kf); p.NeedsEncode() {
		t.Fatalf("test range must not need any encoding: %+v", p)
	}

	viaSmart := filepath.Join(dir, "via_smart.mp4")
	if _, err := Write(context.Background(), src, viaSmart, r, testProfile, nil, WriteOptions{}); err != nil {
		t.Fatalf("smartcut.Write: %v", err)
	}
	viaPlain := filepath.Join(dir, "via_plain.mp4")
	if err := videocut.Write(context.Background(), src, viaPlain, r, nil); err != nil {
		t.Fatalf("videocut.Write: %v", err)
	}

	gotFrames := decodedFrameHashes(t, viaSmart, 0, 0)
	wantFrames := decodedFrameHashes(t, viaPlain, 0, 0)
	if len(gotFrames) != len(wantFrames) {
		t.Fatalf("frame counts differ: smart=%d plain=%d", len(gotFrames), len(wantFrames))
	}
	for i := range wantFrames {
		if gotFrames[i] != wantFrames[i] {
			t.Errorf("frame %d differs between smartcut.Write and videocut.Write on an already-aligned range", i)
			break
		}
	}
	if left := scratchLeftBehind(t, dir); len(left) > 0 {
		t.Errorf("the delegated path must never create smartcut scratch files: %v", left)
	}
}

// TestWriteReportsProgressAcrossHeadAndTail: OnProgress covers the two
// re-encoded segments as one run — duration is head+tail, and the tail's
// positions continue from the head's end. A head can run long once
// open-GOP keyframes are skipped, so it deserves a percent.
func TestWriteReportsProgressAcrossHeadAndTail(t *testing.T) {
	requireTools(t)
	dir := t.TempDir()
	src := synthFixture(t, dir, "clip.mp4", 10, "0,1.52,3.0,6.0")
	r := videocut.Range{Start: 2.0, End: 7.0} // head 2..3, copy 3..6, tail 6..7

	var mu sync.Mutex
	var calls int
	var lastDuration, maxSec float64
	dst := filepath.Join(dir, "cut.mp4")
	plan, err := Write(context.Background(), src, dst, r, testProfile, nil, WriteOptions{
		OnOutput: func(string) {},
		OnProgress: func(sec, duration float64) {
			mu.Lock()
			defer mu.Unlock()
			calls++
			lastDuration = duration
			maxSec = max(maxSec, sec)
		},
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !plan.HeadEncode || !plan.TailEncode || plan.WholeEncode {
		t.Fatalf("range must take the head/middle/tail path; got %+v", plan)
	}
	if calls == 0 {
		t.Fatal("OnProgress was never called — ffmpeg always flushes at least one progress block under -progress pipe:1")
	}
	want := (plan.MiddleStart - r.Start) + (r.End - plan.MiddleEnd)
	if d := lastDuration - want; d > 1e-6 || d < -1e-6 {
		t.Errorf("OnProgress duration = %v, want head+tail %v", lastDuration, want)
	}
	if maxSec <= plan.MiddleStart-r.Start {
		t.Errorf("max position %v never passed the head's %v: the tail must continue from it", maxSec, plan.MiddleStart-r.Start)
	}
}

// TestWriteRestoresRating mirrors internal/videocut's own identical test:
// ffmpeg's mov/mp4 muxer drops the 'rate' atom on any remux, so Write's own
// Fixup must re-apply it.
func TestWriteRestoresRating(t *testing.T) {
	requireTools(t)
	if _, err := exec.LookPath("kid3-cli"); err != nil {
		t.Skip("kid3-cli not installed")
	}
	dir := t.TempDir()
	src := synthFixture(t, dir, "clip.mp4", 10, "0,1.52,3.0,6.0")
	if out, err := exec.Command("kid3-cli", "-c", "set rating 80", src).CombinedOutput(); err != nil {
		t.Skipf("kid3-cli set rating: %v: %s", err, out)
	}

	rating := 4
	dst := filepath.Join(dir, "cut.mp4")
	r := videocut.Range{Start: 2.0, End: 7.0} // off-keyframe both ends, copy 3..6
	if _, err := Write(context.Background(), src, dst, r, testProfile, &rating, WriteOptions{}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	out, err := exec.Command("kid3-cli", "-c", "get rating", dst).Output()
	if err != nil {
		t.Fatalf("kid3-cli get rating: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "80" {
		t.Errorf("rating after smart cut = %q, want 80", got)
	}
}

// TestWriteRefusesUnsupportedCodec confirms a source codec this package
// has no re-encode mapping for is refused rather than silently mishandled
// — mpeg4 (still an MP4-legal video codec, unlike vp9/av1 which are not
// normally muxed in MP4 at all) stands in for "anything that is not h264
// or hevc".
func TestWriteRefusesUnsupportedCodec(t *testing.T) {
	requireTools(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25:duration=8",
		"-force_key_frames", "0,2.0,4.0,6.0",
		"-c:v", "mpeg4", "-pix_fmt", "yuv420p", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing mpeg4 fixture: %v: %s", err, out)
	}
	lines := probeStreamLines(t, src)
	if !strings.Contains(strings.Join(lines, " "), "mpeg4") {
		t.Skip("environment's ffmpeg did not actually produce an mpeg4 stream")
	}

	kf, err := keyframes.Index(context.Background(), src, keyframes.Window{})
	if err != nil {
		t.Fatalf("keyframes.Index: %v", err)
	}
	r := videocut.Range{Start: 1.0, End: 5.0} // head 1..2, copy 2..4, tail 4..5
	if p := PlanCut(r, kf); !p.NeedsEncode() || p.WholeEncode {
		t.Fatalf("test range must require encoding for this check to reach the codec guard: %+v", p)
	}

	dst := filepath.Join(dir, "cut.mp4")
	_, err = Write(context.Background(), src, dst, r, testProfile, nil, WriteOptions{})
	if err == nil {
		t.Fatal("Write on an mpeg4 source needing an encode must be refused")
	}
	if !errors.Is(err, ErrUnsupportedCodec) {
		t.Errorf("want ErrUnsupportedCodec; got %v", err)
	}
	if _, err := os.Stat(dst); err == nil {
		t.Error("a refused write must not produce a destination file")
	}
	if left := scratchLeftBehind(t, dir); len(left) > 0 {
		t.Errorf("a refusal before any ffmpeg pass must leave no scratch files: %v", left)
	}
}

// TestVerifyRejectsWrongDuration exercises Write's own post-assembly
// sanity check directly against a real (short-circuited) file, without
// needing to force an actual assembly failure end to end.
func TestVerifyRejectsWrongDuration(t *testing.T) {
	requireTools(t)
	dir := t.TempDir()
	src := synthFixture(t, dir, "clip.mp4", 5, "0")

	ctx := context.Background()
	oneAudio := streamCounts{audio: 1}
	if err := verify(ctx, src, videocut.Range{Start: 0, End: 5}, oneAudio); err != nil {
		t.Errorf("a correct duration/stream match must verify clean: %v", err)
	}
	if err := verify(ctx, src, videocut.Range{Start: 0, End: 5}, streamCounts{audio: 2}); err == nil {
		t.Error("a result missing a kept audio track must fail verification")
	}
	if err := verify(ctx, src, videocut.Range{Start: 0, End: 5}, streamCounts{audio: 1, subtitles: 1}); err == nil {
		t.Error("a result missing a kept subtitle track must fail verification")
	}
	if err := verify(ctx, src, videocut.Range{Start: 0, End: 500}, oneAudio); err == nil {
		t.Error("a wildly wrong requested duration must fail verification")
	}
	// verify() itself returns a plain error; verifyAndRestoreRating is what
	// wraps it in ErrVerificationFailed one layer up — confirmed directly
	// below via the Fixup closure it returns.
	fixup := verifyAndRestoreRating(ctx, videocut.Range{Start: 0, End: 500}, oneAudio, nil)
	if err := fixup(src); !errors.Is(err, ErrVerificationFailed) {
		t.Errorf("verifyAndRestoreRating must wrap a verification failure in ErrVerificationFailed; got %v", err)
	}
}

// videoFrameCount counts path's video packets.
func videoFrameCount(t *testing.T, path string) int {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-count_packets", "-select_streams", "v:0",
		"-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("counting frames: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(strings.Split(string(out), "\n")[0]))
	if err != nil {
		t.Fatalf("counting frames: %q", out)
	}
	return n
}

// TestWriteHEVCOpenGOPNoHeadTail: a Start on an open-GOP keyframe needs no
// head; an End off-keyframe re-encodes from where the last copied
// keyframe's leading pictures begin. Exact frame count, clean decode.
func TestWriteHEVCOpenGOPNoHeadTail(t *testing.T) {
	requireTools(t)
	dir := t.TempDir()
	src := synthHEVCFixture(t, dir, "clip.mp4", 12, "0,1.52,3.0,3.2,6.0,9.52")
	r := videocut.Range{Start: 3.0, End: 7.0}
	dst := filepath.Join(dir, "cut.mp4")
	plan, err := Write(context.Background(), src, dst, r, testProfile, nil, WriteOptions{})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if plan.HeadEncode || !plan.TailEncode {
		t.Fatalf("want copy then tail; got %+v", plan)
	}
	if n := videoFrameCount(t, dst); n != 100 {
		t.Errorf("result has %d video frames, want 100", n)
	}
	warnings := decodeWarnings(t, dst)
	for _, marker := range corruptionMarkers {
		if strings.Contains(warnings, marker) {
			t.Errorf("result shows corruption marker %q", marker)
		}
	}
}

// TestWriteHEVCMatchesSourceWPP: the source's WPP setting is not ours to
// pick. A phone, a hardware encoder, or an x265 with no thread pool (as in
// the 0.1.5 and 0.1.6 containers) writes without it, and our own x265 may
// default either way, so both kinds must splice. Fixtures made with the
// encoder's defaults cannot catch a mismatch: they always agree with it.
func TestWriteHEVCMatchesSourceWPP(t *testing.T) {
	requireTools(t)
	for _, wpp := range []bool{true, false} {
		setting := "wpp=0"
		if wpp {
			setting = "wpp=1"
		}
		t.Run(setting, func(t *testing.T) {
			dir := t.TempDir()
			// A named pool size, so the fixture gets WPP even where x265
			// makes no pool of its own.
			src := synthHEVCFixture(t, dir, "clip.mp4", 12, "0,1.52,3.0,3.2,6.0,9.52",
				"-x265-params", "pools=4:"+setting)
			if got, ok := sourceHEVC(context.Background(), src); !ok || (got["entropy_coding_sync_enabled_flag"] == 1) != wpp {
				t.Fatalf("fixture: sourceHEVC = %v (read %t), want WPP %t", got, ok, wpp)
			}
			// 2.0 re-encodes a head and a tail; 3.0 only a tail, so the
			// joined track takes the source's parameter sets instead.
			for _, start := range []float64{2.0, 3.0} {
				dst := filepath.Join(dir, fmt.Sprintf("cut-%g.mp4", start))
				r := videocut.Range{Start: start, End: 8.0}
				if _, err := Write(context.Background(), src, dst, r, testProfile, nil, WriteOptions{}); err != nil {
					t.Errorf("cut from %g: %v", start, err)
				}
			}
		})
	}
}

func TestEdgeX265Args(t *testing.T) {
	log := []byte(`[trace_headers @ 0x1] 174         log2_min_luma_coding_block_size_minus3                      1 = 0
[trace_headers @ 0x1] 175         log2_diff_max_min_luma_coding_block_size                  011 = 2
[trace_headers @ 0x1] 178         log2_min_luma_transform_block_size_minus2                   1 = 0
[trace_headers @ 0x1] 179         log2_diff_max_min_luma_transform_block_size             00100 = 3
[trace_headers @ 0x1] 188         sample_adaptive_offset_enabled_flag                         0 = 0
[trace_headers @ 0x1] 24          entropy_coding_sync_enabled_flag                            1 = 1
[trace_headers @ 0x1] 20          pps_cb_qp_offset                                      00111 = -3
[trace_headers @ 0x1] 170         sps_max_num_reorder_pics[0]                               1 = 0
`)
	p := parseHEVC(log)
	if p["pps_cb_qp_offset"] != -3 || p["entropy_coding_sync_enabled_flag"] != 1 || p["sample_adaptive_offset_enabled_flag"] != 0 {
		t.Fatalf("parseHEVC = %v", p)
	}
	if q := parseHEVC([]byte("no parameter sets here")); len(q) != 0 {
		t.Errorf("a log without the fields must read as empty, got %v", q)
	}
	got := strings.Join(edgeX265Args("pools=8", p), " ")
	for _, want := range []string{"pools=8", "wpp=1", "sao=0", "cbqpoffs=-3", "ctu=32", "min-cu-size=8", "max-tu-size=32", "bframes=0"} {
		if !strings.Contains(got, want) {
			t.Errorf("edgeX265Args = %q, missing %q", got, want)
		}
	}
	if got := strings.Join(edgeX265Args("", nil), " "); got != "" {
		t.Errorf("an unread source with no pool must add nothing, got %q", got)
	}
	if got := strings.Join(edgeX265Args("pools=8", nil), " "); got != "-x265-params pools=8" {
		t.Errorf("an unread source keeps the pool only, got %q", got)
	}
}
