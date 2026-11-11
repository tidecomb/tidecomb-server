package scan

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/convert"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// audioOptions is the legacy-audio conversion pass, mirroring aviOptions.
func audioOptions() ConvertOptions {
	return ConvertOptions{
		Exts:      []string{".aac", ".wav", ".wma"},
		Quality:   convert.DefaultQuality,
		ProgressW: io.Discard,
	}
}

// synthAudio writes a tiny real audio file in the given codec. It skips
// rather than fails when the local ffmpeg lacks an encoder, since wmav2 in
// particular is build-time optional.
func synthAudio(t *testing.T, path, codec string) {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-y", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.4",
		"-c:a", codec, path).CombinedOutput()
	if err != nil {
		t.Skipf("cannot synthesize %s with this ffmpeg: %v: %s", codec, err, out)
	}
}

// audioLib is a testSetup whose library holds audio rather than video.
func audioLib(t *testing.T) (lib config.Library) {
	t.Helper()
	return config.Library{ID: "a", Path: t.TempDir(), Type: config.MediaTypeAudio}
}

// TestConvertAudioTargetsM4A is the core of the audio path: the destination
// is .m4a, not .mp4. Getting this wrong would index a converted audio file
// as a video with no picture, since the scanner derives a file's kind from
// its extension.
func TestConvertAudioTargetsM4A(t *testing.T) {
	requireFFmpeg(t)
	lib := audioLib(t)
	synthAudio(t, filepath.Join(lib.Path, "song.wav"), "pcm_s16le")

	res, err := ConvertContainers(context.Background(), nil, lib, audioOptions())
	if err != nil {
		t.Fatal(err)
	}
	if res.Converted != 1 {
		t.Fatalf("result: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, "song.m4a")); err != nil {
		t.Fatalf("song.m4a missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, "song.mp4")); !os.IsNotExist(err) {
		t.Error("audio must not be converted into a .mp4")
	}
	if _, err := os.Stat(filepath.Join(lib.Path, "song.wav")); !os.IsNotExist(err) {
		t.Error("the original should have been retired")
	}
	// The result really is AAC audio with no video stream.
	tech := techFor(t, filepath.Join(lib.Path, "song.m4a"))
	if tech.AudioCodec != "aac" {
		t.Errorf("audio codec = %q, want aac", tech.AudioCodec)
	}
	if tech.VideoCodec != "" {
		t.Errorf("converted audio should carry no video stream, got %q", tech.VideoCodec)
	}
}

// TestConvertAudioCopiesAAC pins the lossless case: raw ADTS .aac is already
// AAC, so it is remuxed into .m4a without re-encoding.
//
// The assertion is on the reported plan rather than a hash of the output.
// ADTS and MP4 frame the same AAC samples differently — ADTS puts a 7-byte
// header on every frame and MP4 does not — so a stream copy legitimately
// changes the packet bytes, and comparing them would fail on a conversion
// that did exactly the right thing.
func TestConvertAudioCopiesAAC(t *testing.T) {
	requireFFmpeg(t)
	lib := audioLib(t)
	synthAudio(t, filepath.Join(lib.Path, "track.aac"), "aac")

	var log strings.Builder
	opts := audioOptions()
	opts.ProgressW = &log
	res, err := ConvertContainers(context.Background(), nil, lib, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Converted != 1 {
		t.Fatalf("result: %+v", res)
	}
	if got := log.String(); !strings.Contains(got, "(copy)") || strings.Contains(got, "re-encode") {
		t.Errorf("aac should be reported as a copy, not a re-encode: %q", got)
	}
	if tech := techFor(t, filepath.Join(lib.Path, "track.m4a")); tech.AudioCodec != "aac" {
		t.Errorf("audio codec = %q, want aac", tech.AudioCodec)
	}
}

// TestConvertAudioDryRunReportsReencode makes sure the lossy case is visible
// before it happens. Converting a .wav re-encodes it, and the whole reason
// the action is user-driven is that the report says so first.
func TestConvertAudioDryRunReportsReencode(t *testing.T) {
	requireFFmpeg(t)
	lib := audioLib(t)
	synthAudio(t, filepath.Join(lib.Path, "song.wav"), "pcm_s16le")

	var log strings.Builder
	opts := audioOptions()
	opts.DryRun = true
	opts.ProgressW = &log
	res, err := ConvertContainers(context.Background(), nil, lib, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Planned != 1 || res.Converted != 0 {
		t.Fatalf("result: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, "song.wav")); err != nil {
		t.Error("a dry run must not touch the original")
	}
	if got := log.String(); !strings.Contains(got, "re-encode") || !strings.Contains(got, "song.m4a") {
		t.Errorf("dry run should name the target and say it re-encodes: %q", got)
	}
}

// TestConvertAudioPreservesRecordIdentity is the audio counterpart of the
// .avi identity test: the path changes with the extension, so without the
// id-preserving reindex a rescan would purge and re-add, silently dropping
// the file out of every collection it belonged to.
func TestConvertAudioPreservesRecordIdentity(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	lib.Type = config.MediaTypeAudio
	synthAudio(t, filepath.Join(lib.Path, "song.wav"), "pcm_s16le")

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{}); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)
	beforeCsig := csigOf(t, s, before.ID)

	if _, err := ConvertContainers(ctx, s, lib, audioOptions()); err != nil {
		t.Fatal(err)
	}

	after := oneFile(t, s)
	if after.ID != before.ID {
		t.Fatalf("record id changed: %s -> %s (collection membership is lost)", before.ID, after.ID)
	}
	if after.Path != "song.m4a" {
		t.Errorf("path = %q, want song.m4a", after.Path)
	}
	if after.Type != string(config.MediaTypeAudio) {
		t.Errorf("converted file should still index as audio, got %q", after.Type)
	}
	// csig must be recomputed after the bytes change, or a later `mv` of
	// this file loses its id.
	if afterCsig := csigOf(t, s, after.ID); afterCsig == "" {
		t.Error("csig is empty after conversion; move detection would silently break")
	} else if afterCsig == beforeCsig {
		t.Error("csig was not recomputed after the bytes changed")
	}
}

// TestLegacyAudioRatingsReadInPlace is the counterweight to conversion: a
// legacy file that can already carry a rating keeps it without being
// converted at all, which is what makes converting a choice rather than the
// only way to be rated. kid3 writes POPM into raw ADTS .aac at offset 0 and
// into a .wav's "ID3 " RIFF chunk; both must come back out through a scan.
func TestLegacyAudioRatingsReadInPlace(t *testing.T) {
	requireFFmpeg(t)
	if !tagwrite.Available() {
		t.Skip("kid3-cli not available")
	}
	for _, c := range []struct{ name, codec string }{
		{"track.aac", "aac"},
		{"song.wav", "pcm_s16le"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, lib := testSetup(t)
			ctx := context.Background()
			lib.Type = config.MediaTypeAudio
			path := filepath.Join(lib.Path, c.name)
			synthAudio(t, path, c.codec)
			// 80 is four stars on the percent scale tagwrite writes.
			if err := tagwrite.ApplyRaw(path, [][2]string{{"rating", "80"}}); err != nil {
				t.Skipf("kid3 cannot rate %s here: %v", c.name, err)
			}

			if _, err := Scan(ctx, s, lib); err != nil {
				t.Fatal(err)
			}
			if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{}); err != nil {
				t.Fatal(err)
			}
			got := oneFile(t, s).Rating
			if got == nil {
				t.Fatalf("no rating read from %s; a legacy file that can be rated must keep it", c.name)
			}
			if *got != 4 {
				t.Errorf("rating = %d, want 4 stars read in place from %s", *got, c.name)
			}
		})
	}
}

// TestConvertAudioPreservesRating is the regression for a bug the unit tests
// missed and an end-to-end run caught: restoreRating read only the MP4 'rate'
// atom, so converting a rated .wav or .aac silently unrated it. The rating
// lives in ID3 POPM there, and in ASF for .wma — none of which the ilst
// parser can see, so the read dispatches through kid3 for non-MP4 sources.
func TestConvertAudioPreservesRating(t *testing.T) {
	requireFFmpeg(t)
	if !tagwrite.Available() {
		t.Skip("kid3-cli not available")
	}
	for _, c := range []struct{ name, codec string }{
		{"song.wav", "pcm_s16le"},
		{"track.aac", "aac"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, lib := testSetup(t)
			ctx := context.Background()
			lib.Type = config.MediaTypeAudio
			src := filepath.Join(lib.Path, c.name)
			synthAudio(t, src, c.codec)
			if err := tagwrite.ApplyRaw(src, [][2]string{{"rating", "80"}}); err != nil {
				t.Skipf("kid3 cannot rate %s here: %v", c.name, err)
			}
			if _, err := Scan(ctx, s, lib); err != nil {
				t.Fatal(err)
			}
			if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := ConvertContainers(ctx, s, lib, audioOptions()); err != nil {
				t.Fatal(err)
			}

			got := oneFile(t, s).Rating
			if got == nil {
				t.Fatal("the star rating was lost across the conversion")
			}
			if *got != 4 {
				t.Errorf("rating = %d, want the source's 4 stars", *got)
			}
		})
	}
}
