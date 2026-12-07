---
paths:
  - "internal/**/*.go"
---

# Go package docs

Before changing a package under `internal/`, read its package doc comment (`go doc ./internal/<pkg>`). The comment holds why the package exists and the invariants that must not be "simplified" away; it lives in the package's `doc.go`.

Packages whose doc comment carries a long rationale: `mp4tags`, `telemetry`, `metrics`, `dateset`, `schedule`, `discovery`, plus `smartcut`, `hls` and `videocut`.

A new package-level invariant goes in that package's `doc.go`, not in the root `CLAUDE.md`. Keep one `// Package x` comment per package, in `doc.go`.
