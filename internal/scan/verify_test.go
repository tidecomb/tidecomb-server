package scan

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
)

// settle indexes lib and then stamps every row with a witness matching its
// current stat plus a correct content signature — i.e. the state a scan
// leaves behind once extraction has succeeded. Tests can then perturb a file
// and assert precisely which tier notices.
func settle(t *testing.T, s *db.Store, lib config.Library) {
	t.Helper()
	ctx := context.Background()
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	rows, err := s.PendingFiles(ctx, lib.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var patches []db.Patch
	for _, r := range rows {
		abs := filepath.Join(lib.Path, filepath.FromSlash(r.Path))
		sig, err := ContentSignature(abs)
		if err != nil {
			t.Fatal(err)
		}
		patches = append(patches, db.Patch{ID: r.ID, Set: map[string]any{
			"meta_mtime": r.Mtime, "meta_size": r.Size, "csig": sig,
		}})
	}
	if err := s.ApplyPatches(ctx, patches); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.PendingFiles(ctx, lib.ID, false); len(p) != 0 {
		t.Fatalf("precondition: %d files still pending after settling", len(p))
	}
}

// rewriteKeepingStat replaces a file's contents with equal-length bytes and
// restores its modification time — the one edit shape the stat witness
// cannot see. A real-world instance: a tagger rewriting tags into existing
// padding, run in mtime-preserving mode.
func rewriteKeepingStat(t *testing.T, path, content string) {
	t.Helper()
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(content)) != before.Size() {
		t.Fatalf("test bug: replacement is %d bytes, original %d", len(content), before.Size())
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Now(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("test bug: stat moved (%d/%v -> %d/%v)",
			before.Size(), before.ModTime(), after.Size(), after.ModTime())
	}
}

func jobPaths(jobs []pendingFile) []string {
	out := make([]string, len(jobs))
	for i, j := range jobs {
		out[i] = j.rel
	}
	return out
}

// TestVerifyCatchesStatPreservingEdit is the whole reason --verify exists:
// an edit that preserves both mtime and size is invisible to the stat
// witness and must be caught by content.
func TestVerifyCatchesStatPreservingEdit(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	edited := addFile(t, lib.Path, "a.mp4", "original-bytes")
	addFile(t, lib.Path, "b.mp4", "untouched-file")
	settle(t, s, lib)

	rewriteKeepingStat(t, edited, "rewritten-tags")

	// Tier 1 cannot see it — that is the premise, so assert it explicitly.
	statPending, err := pendingFiles(ctx, s, lib, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(statPending) != 0 {
		t.Fatalf("stat witness saw %v; the test no longer covers what it claims", jobPaths(statPending))
	}

	// Tier 2 does.
	jobs, err := verifiedPendingFiles(ctx, s, lib, MetaOptions{Workers: 2}, &MetaResult{})
	if err != nil {
		t.Fatal(err)
	}
	if got := jobPaths(jobs); len(got) != 1 || got[0] != "a.mp4" {
		t.Fatalf("verify = %v, want exactly [a.mp4]", got)
	}
}

// TestVerifyUnionsStatWitness checks --verify is strictly more thorough
// than a plain scan: files the cheap predicate already flagged stay in the
// set (and are not hashed to re-prove it).
func TestVerifyUnionsStatWitness(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	statChanged := addFile(t, lib.Path, "a.mp4", "original-bytes")
	sigChanged := addFile(t, lib.Path, "b.mp4", "original-bytes")
	addFile(t, lib.Path, "c.mp4", "untouched-file")
	settle(t, s, lib)

	// An ordinary edit: size moves, so tier 1 flags it.
	if err := os.WriteFile(statChanged, []byte("much longer contents now"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Scan(ctx, s, lib); err != nil { // refresh the stored stat
		t.Fatal(err)
	}
	// A stat-preserving edit: only tier 2 flags it.
	rewriteKeepingStat(t, sigChanged, "rewritten-tags")

	jobs, err := verifiedPendingFiles(ctx, s, lib, MetaOptions{Workers: 2}, &MetaResult{})
	if err != nil {
		t.Fatal(err)
	}
	got := jobPaths(jobs)
	if len(got) != 2 {
		t.Fatalf("verify = %v, want a.mp4 and b.mp4", got)
	}
	seen := map[string]bool{got[0]: true, got[1]: true}
	if !seen["a.mp4"] || !seen["b.mp4"] {
		t.Fatalf("verify = %v, want a.mp4 and b.mp4", got)
	}
}

// TestVerifyQueuesUnsignedFiles covers rows indexed before content
// signatures existed: they have nothing to compare against and need one for
// move detection, so verify extracts them.
func TestVerifyQueuesUnsignedFiles(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	addFile(t, lib.Path, "a.mp4", "original-bytes")
	settle(t, s, lib)

	rows, _ := s.PendingFiles(ctx, lib.ID, true)
	if err := s.ApplyPatches(ctx, []db.Patch{
		{ID: rows[0].ID, Unset: []string{"csig"}},
	}); err != nil {
		t.Fatal(err)
	}

	jobs, err := verifiedPendingFiles(ctx, s, lib, MetaOptions{Workers: 2}, &MetaResult{})
	if err != nil {
		t.Fatal(err)
	}
	if got := jobPaths(jobs); len(got) != 1 || got[0] != "a.mp4" {
		t.Fatalf("verify = %v, want [a.mp4] (no stored signature)", got)
	}
}

// TestVerifyIgnoresUnreadableFiles: a file that cannot be read is left
// alone rather than queued. Extraction would fail on it too, and treating
// the read error as "changed" would re-queue it on every verify pass.
func TestVerifyIgnoresUnreadableFiles(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	gone := addFile(t, lib.Path, "a.mp4", "original-bytes")
	settle(t, s, lib)

	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}

	jobs, err := verifiedPendingFiles(ctx, s, lib, MetaOptions{Workers: 2}, &MetaResult{})
	if err != nil {
		t.Fatal(err)
	}
	if got := jobPaths(jobs); len(got) != 0 {
		t.Fatalf("verify = %v, want nothing (the file is unreadable)", got)
	}
}
