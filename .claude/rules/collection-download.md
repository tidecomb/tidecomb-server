---
paths:
  - "internal/server/collectionzip*.go"
  - "web/src/collections.tsx"
---

# Collection download

**Download…** in a collection's share menu is one ZIP streamed from
`GET /api/collections/{id}/download` (`internal/server/collectionzip.go`), after
a dialog fed by `.../download/summary`. Both use `planCollectionZip`, which uses
the same member resolution as `/items`, so permissions cannot differ. A
selection is the same two routes as `POST` with a form field `ids` (too long for
a URL), which only ever narrows the members; the web submits a real form so the
browser saves the response.

- **Never build the archive on disk.** Streaming is what makes a restart or a
  dropped connection leave nothing to clean up, at up to the cap per download.
- **Stored, not compressed**: media is already compressed.
- **Capped at 2 GiB** (`defaultCollectionZipMax`) by size, never by file kind.
  Sizes come from disk, and each entry is copied to exactly that size.
- **A failure after the first byte panics with `http.ErrAbortHandler`**, so the
  browser reports a failed download instead of saving a ZIP that is missing files.
- No `Content-Length` and no resume.
