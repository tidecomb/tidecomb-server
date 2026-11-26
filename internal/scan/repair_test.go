package scan

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// TestTrimTruncated: a faststart file cut short is ended cleanly at the
// media that is present — whole afterwards, shorter by about what the
// sample tables said was missing, and decodable to the end.
func TestTrimTruncated(t *testing.T) {
	root := t.TempDir()
	p := mtest.FaststartClip(t, root, "cut.mp4", 8)
	mtest.Truncate(t, p, 12000)
	before, err := mp4tags.Inspect(p)
	if err != nil || before.Missing == 0 {
		t.Fatalf("fixture not truncated: %+v, %v", before, err)
	}

	res, err := TrimTruncated(context.Background(), root, p)
	if err != nil {
		t.Fatalf("TrimTruncated: %v", err)
	}
	// The whole file was rewritten, so the original is kept in the trash,
	// still the truncated original.
	if res.Trashed != ".tc-trash/cut.mp4" {
		t.Errorf("Trashed = %q, want .tc-trash/cut.mp4", res.Trashed)
	}
	if kept, err := mp4tags.Inspect(filepath.Join(root, res.Trashed)); err != nil || kept.Missing != before.Missing {
		t.Errorf("trashed original = %+v, %v; want the untouched truncated file", kept, err)
	}
	if left, _ := filepath.Glob(filepath.Join(root, ".tcrepair-*")); len(left) != 0 {
		t.Errorf("work file left behind: %v", left)
	}
	after, err := mp4tags.Inspect(p)
	if err != nil || !after.Whole() {
		t.Fatalf("after trim: %+v, %v; want whole", after, err)
	}
	if res.After >= res.Before || res.After < res.Before-before.MissingSeconds-2 {
		t.Errorf("length %.2f -> %.2f with %.2fs missing; want about the present length",
			res.Before, res.After, before.MissingSeconds)
	}
	if tech, err := mediainfo.Probe(p); err != nil || tech.Duration != res.After {
		t.Errorf("probe after trim = %v, %v; want %.2f", tech, err, res.After)
	}
	if out, err := exec.Command("ffmpeg", "-v", "error", "-i", p, "-f", "null", "-").CombinedOutput(); err != nil || len(out) > 0 {
		t.Errorf("trimmed file does not decode cleanly: %v: %s", err, out)
	}
}

func TestTrimTruncatedRefusesWholeFile(t *testing.T) {
	root := t.TempDir()
	p := mtest.FaststartClip(t, root, "whole.mp4", 2)
	if _, err := TrimTruncated(context.Background(), root, p); err == nil {
		t.Fatal("TrimTruncated on a whole file succeeded; want a refusal")
	}
}
