package setup

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// TestRegistryIsWellFormed validates the real registry — deliberately not a
// swapped-in fixture, which is what every other test in this package uses.
//
// A malformed entry here is not a cosmetic problem. The digest is the only
// thing standing between an operator and whatever the far end serves, and
// AssetFile is joined onto the data dir and then written to. Catching a
// typo at test time rather than at install time is the entire point, and
// this is the guard the next feature to add a component (face recognition)
// inherits without having to think about it.
func TestRegistryIsWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range Components {
		t.Run(c.Name, func(t *testing.T) {
			if c.Name == "" {
				t.Fatal("component has no name; Name is also its URL path segment")
			}
			if seen[c.Name] {
				t.Fatalf("duplicate component name %q — the install route resolves by name and would be ambiguous", c.Name)
			}
			seen[c.Name] = true

			if c.Kind != KindLocalAsset {
				t.Errorf("kind = %q, want %q (the only implemented kind)", c.Kind, KindLocalAsset)
			}
			if strings.TrimSpace(c.Enables) == "" {
				t.Error("Enables is empty; a component nobody can tell the purpose of is what this registry exists to avoid")
			}

			// AssetFile is joined onto the data dir and then written to. A
			// separator or a .. would put an install outside the plugin
			// directory entirely.
			if c.AssetFile == "" {
				t.Fatal("AssetFile is empty")
			}
			if c.AssetFile != filepath.Base(c.AssetFile) ||
				strings.ContainsAny(c.AssetFile, `/\`) ||
				c.AssetFile == "." || c.AssetFile == ".." {
				t.Fatalf("AssetFile %q must be a bare file name: it is joined onto the data dir and written to", c.AssetFile)
			}
			// Confirm the invariant rather than only the spelling: the
			// resolved path must actually stay under the plugin dir.
			dir := filepath.Join("/data", Dir)
			if got := Path("/data", c); !strings.HasPrefix(got, dir+string(filepath.Separator)) {
				t.Fatalf("Path resolved to %q, which escapes %q", got, dir)
			}

			// A pinned download is all-or-nothing. Half of one is a
			// component that either fetches unverified bytes or advertises
			// a digest for something it will never fetch.
			if (c.DownloadURL == "") != (c.SHA256 == "") {
				t.Fatalf("DownloadURL and SHA256 must be set together (url=%q, digest=%q)", c.DownloadURL, c.SHA256)
			}
			if c.DownloadURL == "" {
				return // install-by-hand only: a legitimate entry
			}

			// https, checked here as well as in Install: a registry entry
			// that could never install is a bug to catch at build time, not
			// a 500 for whoever presses the button.
			if err := checkURL(c.DownloadURL); err != nil {
				t.Errorf("DownloadURL: %v", err)
			}
			if !strings.HasPrefix(c.DownloadURL, "https://") {
				t.Errorf("DownloadURL %q is not https; the loopback exception is for tests, not the registry", c.DownloadURL)
			}
			if !hex64.MatchString(c.SHA256) {
				t.Errorf("SHA256 %q is not 64 lowercase hex characters", c.SHA256)
			}
			// Install checks the size exactly, so a wrong or absent one
			// fails every install of this component.
			if c.SizeBytes <= 0 {
				t.Errorf("SizeBytes = %d; Install compares it exactly, so an unset size can never match", c.SizeBytes)
			}
			if c.SourceURL != "" && !strings.HasPrefix(c.SourceURL, "https://") {
				t.Errorf("SourceURL %q is not https; it is rendered as a link for an operator to follow", c.SourceURL)
			}
		})
	}
}

// TestWhisperBaseIsRegistered pins the one entry stage 4 added.
//
// The digest is asserted literally. That is the point: this test fails if
// anyone edits it, which is exactly the review moment a change to a pinned
// security value should force. Verified 2026-09-03 two independent ways —
// computed from the downloaded bytes, and matched against the SHA-256
// Hugging Face publishes as the file's LFS object id.
func TestWhisperBaseIsRegistered(t *testing.T) {
	var c Component
	for _, e := range Components {
		if e.Name == "whisper-base" {
			c = e
		}
	}
	if c.Name == "" {
		t.Fatal("whisper-base is not registered")
	}
	if c.AssetFile != "ggml-base.bin" {
		t.Errorf("AssetFile = %q; whisper.cpp's own name for this file is ggml-base.bin", c.AssetFile)
	}
	if want := "60ed5bc3dd14eea856493d334349b405782ddcaf0028d4b5df4088345fba2efe"; c.SHA256 != want {
		t.Errorf("SHA256 = %q, want %q", c.SHA256, want)
	}
	if c.SizeBytes != 147951465 {
		t.Errorf("SizeBytes = %d, want 147951465", c.SizeBytes)
	}
	// ⚠️ This assertion is inverted from what it used to be, and the
	// reversal is the lesson. It previously required the text to say "not
	// built yet", which locked in wording rather than detecting truth: the
	// moment the transcribe API landed the sentence became false and the
	// test went on passing, because it only fires when someone *edits* the
	// string. A guard that cannot notice the thing it guards against is a
	// reminder, not a check.
	//
	// Now it fails if the stale claim comes back.
	for _, stale := range []string{"not built yet", "nothing uses it yet", "does nothing"} {
		if strings.Contains(c.Enables, stale) {
			t.Errorf("Enables still carries the pre-API claim %q: %q", stale, c.Enables)
		}
	}
	if !strings.Contains(strings.ToLower(c.Enables), "transcription") {
		t.Errorf("Enables no longer says what it enables: %q", c.Enables)
	}
}
