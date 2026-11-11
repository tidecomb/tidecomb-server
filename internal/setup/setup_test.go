package setup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// register swaps in a throwaway registry for one test and restores the real
// one on cleanup. Components is a package var precisely so a test can do
// this — the real registry is empty until a feature adds an entry, and a
// probe with nothing to probe cannot cover the interesting cases.
func register(t *testing.T, cs ...Component) {
	t.Helper()
	prev := Components
	Components = cs
	t.Cleanup(func() { Components = prev })
}

// place writes an asset into the plugins dir the way an operator with no
// network would: by hand, with no installer involved.
func place(t *testing.T, dataDir, name, content string) {
	t.Helper()
	dir := filepath.Join(dataDir, Dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func testComponent() Component {
	return Component{
		Name: "test-model", Kind: KindLocalAsset,
		Enables:   "a capability that would otherwise be unavailable",
		License:   "MIT",
		SourceURL: "https://example.invalid/",
		AssetFile: "test-model.bin",
		SizeBytes: 5,
	}
}

// TestProbeEmptyRegistryMarshalsAsList is the shape bug this guards against:
// a nil slice encodes as null, and a client reading .length on it throws on
// exactly the servers where nothing is installed — which is every server
// until the registry has its first entry.
func TestProbeEmptyRegistryMarshalsAsList(t *testing.T) {
	register(t) // no components at all

	got := Probe(t.TempDir())
	if got == nil {
		t.Fatal("Probe returned a nil slice; an empty registry must still be a list")
	}
	if len(got) != 0 {
		t.Fatalf("probed %d components from an empty registry", len(got))
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "[]" {
		t.Errorf("empty registry marshals to %s, want []", b)
	}
}

func TestProbeAbsent(t *testing.T) {
	c := testComponent()
	register(t, c)
	dataDir := t.TempDir()

	got := Probe(dataDir)
	if len(got) != 1 {
		t.Fatalf("probed %d components, want 1", len(got))
	}
	if got[0].Found {
		t.Error("reported an asset that was never installed as found")
	}
	// The descriptive fields must survive a miss: "not installed" with no
	// explanation of what it enables is the useless report this package
	// exists to avoid.
	if got[0].Enables != c.Enables || got[0].SourceURL != c.SourceURL {
		t.Errorf("absent component lost its description: %+v", got[0])
	}
	if got[0].ExpectedBytes != c.SizeBytes {
		t.Errorf("expected_bytes = %d, want %d", got[0].ExpectedBytes, c.SizeBytes)
	}
	if want := filepath.Join(dataDir, Dir, c.AssetFile); got[0].Path != want {
		t.Errorf("path = %q, want %q", got[0].Path, want)
	}
}

// TestProbeFindsHandPlacedFile is the offline/air-gapped install path. No
// installer ran here, and the probe cannot tell — which is exactly why that
// path costs nothing to support.
func TestProbeFindsHandPlacedFile(t *testing.T) {
	c := testComponent()
	register(t, c)
	dataDir := t.TempDir()
	place(t, dataDir, c.AssetFile, "hello")

	got := Probe(dataDir)[0]
	if !got.Found {
		t.Fatal("a file sitting at the expected path was reported absent")
	}
	if got.Bytes != 5 {
		t.Errorf("bytes = %d, want 5", got.Bytes)
	}
	if got.Path != filepath.Join(dataDir, Dir, c.AssetFile) {
		t.Errorf("path = %q", got.Path)
	}
}

// TestProbeReportsSizeMismatch: a truncated or wrong file is present but
// unusable, and must not read as a clean install.
func TestProbeReportsSizeMismatch(t *testing.T) {
	c := testComponent()
	register(t, c)
	dataDir := t.TempDir()
	place(t, dataDir, c.AssetFile, "hi") // 2 bytes, not the expected 5

	got := Probe(dataDir)[0]
	if !got.Found {
		t.Fatal("truncated file reported absent")
	}
	if got.Bytes == got.ExpectedBytes {
		t.Fatalf("bytes %d == expected %d; the mismatch is invisible", got.Bytes, got.ExpectedBytes)
	}
}

// TestProbeNoDataDir covers the server constructed without one — which the
// test fixtures in internal/server do, so this is a real state, not a
// hypothetical. Nowhere for an asset to be means nothing is found, and no
// relative path is probed.
func TestProbeNoDataDir(t *testing.T) {
	c := testComponent()
	register(t, c)

	got := Probe("")
	if len(got) != 1 {
		t.Fatalf("probed %d components, want 1", len(got))
	}
	if got[0].Found {
		t.Error("reported found with no data dir configured")
	}
	if got[0].Path != "" {
		t.Errorf("path = %q, want empty rather than a relative path", got[0].Path)
	}
}

// TestProbeDirectoryIsNotAnAsset: a directory at the asset path is a
// different problem than a missing file, and must not be reported as an
// installed component.
func TestProbeDirectoryIsNotAnAsset(t *testing.T) {
	c := testComponent()
	register(t, c)
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, Dir, c.AssetFile), 0o755); err != nil {
		t.Fatal(err)
	}

	if Probe(dataDir)[0].Found {
		t.Error("a directory at the asset path was reported as an installed component")
	}
}
