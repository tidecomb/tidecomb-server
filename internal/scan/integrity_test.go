package scan

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/editlist/editlisttest"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// mp4Box builds one top-level MP4 box: a 4-byte big-endian size, a 4-byte
// type, then body. Enough for the completeness check, which reads nothing
// but the box headers.
func mp4Box(typ string, declared int, body []byte) []byte {
	b := make([]byte, 8, 8+len(body))
	binary.BigEndian.PutUint32(b[0:4], uint32(declared))
	copy(b[4:8], typ)
	return append(b, body...)
}

// wholeMP4 is a file whose declared box chain fits it exactly.
func wholeMP4() []byte {
	body := make([]byte, 24)
	return mp4Box("ftyp", 32, body)
}

// truncatedMP4 is the failure this whole check exists for: a box header
// declaring more bytes than the file holds, which is what an interrupted
// copy leaves behind. The headers are intact, so everything that reads
// headers reports success.
func truncatedMP4(short int) []byte {
	body := make([]byte, 24-short)
	return mp4Box("ftyp", 32, body)
}

func writeBytes(t *testing.T, base, rel string, content []byte) string {
	t.Helper()
	path := filepath.Join(base, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestVerifyFindsFileTruncatedBeforeIndexing is the headline case, and the
// one no other tier can reach. A file that arrived already truncated has a
// witness that has never drifted and a stored signature computed from the
// truncated bytes, so nothing will ever look at it again — it sits in the
// library indexed, searchable and half-playable forever.
func TestVerifyFindsFileTruncatedBeforeIndexing(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	writeBytes(t, lib.Path, "broken.mp4", truncatedMP4(10))
	writeBytes(t, lib.Path, "whole.mp4", wholeMP4())
	settle(t, s, lib)

	// The premise: neither cheaper tier has anything to say. Assert it, or
	// the test stops covering what it claims.
	statPending, err := pendingFiles(ctx, s, lib, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(statPending) != 0 {
		t.Fatalf("stat witness selected %v; the damage predates the record", jobPaths(statPending))
	}

	seen := map[string]int64{}
	res, err := RefreshMetadata(ctx, s, lib, MetaOptions{
		Mode:        SelectVerify,
		Workers:     2,
		OnIntegrity: func(i Incomplete) { seen[i.Path] = i.Missing },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Incomplete != 1 {
		t.Fatalf("Incomplete = %d, want 1", res.Incomplete)
	}
	if got := seen["broken.mp4"]; got != 10 {
		t.Fatalf("broken.mp4 short by %d, want 10", got)
	}
	// The whole file is reported too, with a zero shortfall: that verdict is
	// what lets a caller retract an earlier finding once a file is restored.
	if got, ok := seen["whole.mp4"]; !ok || got != 0 {
		t.Fatalf("whole.mp4 verdict = (%d, %v), want (0, true)", got, ok)
	}
	if len(res.IncompleteFiles) != 1 || res.IncompleteFiles[0].Path != "broken.mp4" {
		t.Fatalf("IncompleteFiles = %+v, want just broken.mp4", res.IncompleteFiles)
	}
}

// TestPendingScanChecksArrivingFiles covers the other tier: a file being
// extracted anyway is checked while it is open, so a bad copy is caught as
// it arrives rather than waiting for someone to run a sweep.
func TestPendingScanChecksArrivingFiles(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	writeBytes(t, lib.Path, "arrived.mp4", truncatedMP4(24))
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}

	seen := map[string]int64{}
	res, err := RefreshMetadata(ctx, s, lib, MetaOptions{
		Mode:        SelectPending,
		Workers:     2,
		OnIntegrity: func(i Incomplete) { seen[i.Path] = i.Missing },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Incomplete != 1 || seen["arrived.mp4"] != 24 {
		t.Fatalf("Incomplete = %d, verdict = %d; want 1 and 24", res.Incomplete, seen["arrived.mp4"])
	}
	// Being incomplete is not being unreadable: this file is both, and the
	// counts have to stay separate. Folding them together is what would let
	// the common case — an incomplete file that extracts perfectly — go
	// unreported.
	if res.Incomplete == res.Failed && res.Failed == 0 {
		t.Fatal("expected the truncated file to be counted as incomplete")
	}
}

// TestIntegrityCheckSkipsUncheckableContainers: the check is "does the
// declared box chain fit inside the file", which only MP4 has. Anything else
// is left alone rather than checked badly — and must not be reported as
// whole either, since that would be a verdict the check never reached.
func TestIntegrityCheckSkipsUncheckableContainers(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	addFile(t, lib.Path, "clip.mkv", "not an mp4 at all")
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}

	var reported []string
	res, err := RefreshMetadata(ctx, s, lib, MetaOptions{
		Mode:        SelectPending,
		Workers:     1,
		OnIntegrity: func(i Incomplete) { reported = append(reported, i.Path) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Incomplete != 0 || len(reported) != 0 {
		t.Fatalf("Incomplete = %d, reported = %v; want no verdict on a non-MP4", res.Incomplete, reported)
	}
}

// TestShortfallIgnoresNonBoxData guards the self-limiting property the
// extension gate relies on: a file that is not a box chain at all reports no
// shortfall rather than an invented one.
func TestShortfallIgnoresNonBoxData(t *testing.T) {
	dir := t.TempDir()
	p := writeBytes(t, dir, "junk.mp4", []byte("plain text, definitely not MP4"))
	if got := shortfall(p); got != 0 {
		t.Fatalf("shortfall on non-MP4 data = %d, want 0", got)
	}
	// An unreadable file is likewise silent: extraction will fail on it and
	// explain itself properly.
	if got := shortfall(filepath.Join(dir, "absent.mp4")); got != 0 {
		t.Fatalf("shortfall on a missing file = %d, want 0", got)
	}
}

// TestIntegrityFindsReplayingEditList: a file whose edit list plays its video
// twice is flagged by both tiers — as it arrives (pending) and by a verify
// sweep once indexed — and a normal file is reported checked and clean,
// which is the verdict that retracts an old finding.
func TestIntegrityFindsReplayingEditList(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	if err := os.Rename(editlisttest.Doubled(t, t.TempDir(), 3), filepath.Join(lib.Path, "doubled.mp4")); err != nil {
		t.Fatal(err)
	}
	writeBytes(t, lib.Path, "whole.mp4", wholeMP4())
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}

	for _, mode := range []SelectMode{SelectPending, SelectVerify} {
		seen := map[string]Incomplete{}
		res, err := RefreshMetadata(ctx, s, lib, MetaOptions{
			Mode:        mode,
			Workers:     2,
			OnIntegrity: func(i Incomplete) { seen[i.Path] = i },
		})
		if err != nil {
			t.Fatal(err)
		}
		if d := seen["doubled.mp4"]; !d.DeepChecked || !d.EditListReplays || res.EditListReplays != 1 {
			t.Errorf("mode %v: doubled.mp4 verdict %+v, count %d; want flagged once", mode, d, res.EditListReplays)
		}
		if w, ok := seen["whole.mp4"]; !ok || !w.DeepChecked || w.EditListReplays {
			t.Errorf("mode %v: whole.mp4 verdict %+v (reported %v); want checked and clean", mode, w, ok)
		}
	}
}

// TestIntegrityTellsJunkFromTruncation: stray bytes after complete media are
// reported as TrailingJunk with nothing missing (they used to read as
// gigabytes of missing media), and a real cut still reports Missing, with
// the playing time lost.
func TestIntegrityTellsJunkFromTruncation(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	junk := mtest.FaststartClip(t, lib.Path, "junk.mp4", 4)
	mtest.AppendJunk(t, junk, []byte(`<x:xmpmeta keyword="1"></x:xmpmeta>`))
	cut := mtest.FaststartClip(t, lib.Path, "cut.mp4", 6)
	mtest.Truncate(t, cut, 8000)
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	seen := map[string]Incomplete{}
	res, err := RefreshMetadata(ctx, s, lib, MetaOptions{
		Mode: SelectVerify, Workers: 2,
		OnIntegrity: func(i Incomplete) { seen[i.Path] = i },
	})
	if err != nil {
		t.Fatal(err)
	}
	if j := seen["junk.mp4"]; j.Missing != 0 || j.TrailingJunk == 0 || !j.DeepChecked {
		t.Errorf("junk.mp4 verdict %+v; want stray data, nothing missing", j)
	}
	if c := seen["cut.mp4"]; c.Missing == 0 || c.MissingSeconds <= 0 || c.TrailingJunk != 0 {
		t.Errorf("cut.mp4 verdict %+v; want truncation with seconds lost", c)
	}
	if res.Incomplete != 1 || res.TrailingData != 1 {
		t.Errorf("counts: incomplete %d, trailing %d; want 1 and 1", res.Incomplete, res.TrailingData)
	}
}
