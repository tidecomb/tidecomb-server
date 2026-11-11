// Package setup describes the optional components a server can have on
// disk but does not ship with: files too large, too licence-encumbered, or
// too rarely wanted to bake into every image and every DMG.
//
// The package holds both halves: a registry of what could be installed with
// a probe reporting what actually is (setup.go), and the installer that
// fetches one (install.go). Probe itself remains strictly read-only — it
// stats and nothing more — which is what lets any caller ask what is
// present without that question being able to write anything.
//
// This package imports only the standard library, so neither the database
// nor the HTTP server is dragged along by anything that wants to ask what
// is present. That property survived install.go: net/http is stdlib, and
// the client lives here rather than in internal/server so the fetch path
// can be exercised without standing up an API.
//
// The counterpart to internal/server/serverinfo.go's helper probe: that one
// answers "which exec'd tools does this machine have", this one answers
// "which optional data files does this server have". Both exist because a
// capability that is silently absent is indistinguishable from one that is
// broken.
package setup

import (
	"os"
	"path/filepath"
)

// KindLocalAsset is a component that arrives as one file under the data dir
// and makes no network connection once it is there — a model file, say.
//
// It is the only Kind implemented, and Component.Kind is a plain string
// rather than a defined type so that a second class (a network plugin,
// which would need a host allow-list and an ongoing grant rather than a
// file) can be added when a feature actually needs one. Designing that
// second class before a consumer exists is how its shape gets guessed
// wrong.
const KindLocalAsset = "local_asset"

// Dir is the subdirectory of the data dir optional assets live in, beside
// the thumbnail cache. The data dir is the existing writable location that
// already survives a container restart on a volume.
const Dir = "plugins"

// Component is one optional component the server knows how to describe.
//
// Enables is the field that justifies the whole registry, for the same
// reason helperSpec.enables does: "ggml-base.bin: not installed" tells an
// operator nothing, "speech-to-text transcription is unavailable" tells
// them what they are missing and lets them decide whether they care.
//
// DownloadURL and SHA256 are pinned here, in this repo's own source, at the
// same trust level the Dockerfile's hand-computed tool digests already rely
// on. Install reads them; a component that pins neither is install-by-hand
// only, which is a legitimate entry rather than a broken one.
type Component struct {
	Name      string // stable identifier, also the URL path segment
	Kind      string // KindLocalAsset
	Enables   string // what stops working without it, in a person's words
	License   string // the component's own licence, not this project's
	SourceURL string // where it comes from, for an operator who wants to look

	AssetFile   string // file name under <data dir>/plugins
	DownloadURL string // pinned upstream URL
	SHA256      string // pinned digest of the file at DownloadURL
	SizeBytes   int64  // expected size, so a page can warn before a big fetch
}

// Find returns the registered component with this name.
//
// Exported so a feature can locate its own component without duplicating
// the registry's contents: internal/whisper knows it wants "whisper-base"
// and nothing more, and this package stays ignorant of what any component
// is for.
func Find(name string) (Component, bool) {
	for _, c := range Components {
		if c.Name == name {
			return c, true
		}
	}
	return Component{}, false
}

// Path is where a component's asset belongs. Empty when there is no data
// dir, so a caller cannot accidentally build a relative path and probe (or
// later write) somewhere arbitrary.
func Path(dataDir string, c Component) string {
	if dataDir == "" || c.AssetFile == "" {
		return ""
	}
	return filepath.Join(dataDir, Dir, c.AssetFile)
}

// Status is one component as the dashboard shows it: what it is, plus
// whether it is here.
//
// Bytes and ExpectedBytes are both reported so a mismatch is visible.
// A file of the wrong size is present but not usable, and reporting only
// found=true would present a truncated or half-written asset as a healthy
// one — the failure this whole panel exists to make legible.
type Status struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Enables   string `json:"enables"`
	License   string `json:"license,omitempty"`
	SourceURL string `json:"source_url,omitempty"`

	// Downloadable is whether this component pinned a URL and a digest.
	// A component that did not is install-by-hand only — a legitimate
	// registry entry, not a broken one — and a page that cannot tell the
	// two apart would offer an Install button that can only ever fail.
	Downloadable bool `json:"downloadable"`

	Found         bool   `json:"found"`
	Path          string `json:"path,omitempty"`
	Bytes         int64  `json:"bytes,omitempty"`
	ExpectedBytes int64  `json:"expected_bytes,omitempty"`
}

// Probe reports each registered component's presence under dataDir.
//
// It deliberately does no more than stat. It does not verify checksums:
// these files run to hundreds of megabytes, integrity is established once
// when the file is installed, and re-hashing a gigabyte on every settings
// page load would make the diagnostic the problem. And unlike the helper
// probe it needs no TTL cache to go with that — a handful of os.Stat calls
// is not ten subprocesses.
//
// A file placed here by hand is indistinguishable from one an installer
// wrote, which is what makes the offline/air-gapped path free rather than a
// feature to be built: some deployments will never be permitted to fetch.
//
// The returned slice is always non-nil, so it marshals to [] rather than
// null on the servers where nothing is installed — which is all of them
// until the registry has an entry.
func Probe(dataDir string) []Status {
	out := make([]Status, 0, len(Components))
	for _, c := range Components {
		st := Status{
			Name: c.Name, Kind: c.Kind, Enables: c.Enables,
			License: c.License, SourceURL: c.SourceURL,
			Downloadable:  c.DownloadURL != "" && c.SHA256 != "",
			ExpectedBytes: c.SizeBytes,
		}
		if path := Path(dataDir, c); path != "" {
			st.Path = path
			// Only a regular file counts. A directory sitting at the asset
			// path is not a half-installed component, it is something else
			// entirely, and reporting it as found would send the operator
			// looking for the wrong problem.
			if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() {
				st.Found, st.Bytes = true, fi.Size()
			}
		}
		out = append(out, st)
	}
	return out
}
