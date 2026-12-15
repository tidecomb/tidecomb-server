---
paths:
  - "internal/server/filezip*.go"
  - "web/src/downloadfiles.tsx"
---

# Download selected files as a ZIP

**Download…** in a selection's Actions menu (the browse list, and a collection's
selection bar) is one ZIP streamed from `POST /api/files/download`
(`internal/server/filezip.go`), after a dialog fed by `POST .../summary`. Both
use `planZip`, which resolves the form field `selector` (the bulk actions' JSON:
`ids`, or a search `query`) through `filesForSelector`, so a caller can only
download what they can read. A collection is downloaded by sending its members'
ids; the server has no collection-specific route.

**There is no "download all" and no `GET`**: select all, then download the
selection (the 2026-12 collection routes were removed before any client shipped
them). Do not add one back. A selection is also capped at `maxBatch` files.

- **Never build the archive on disk.** Streaming is what makes a restart or a
  dropped connection leave nothing to clean up, at up to the cap per download.
- **Stored, not compressed**: media is already compressed.
- **Capped at 2 GiB** (`defaultZipMax`) by size, never by file kind. Sizes come
  from disk, and each entry is copied to exactly that size.
- **A failure after the first byte panics with `http.ErrAbortHandler`**, so the
  browser reports a failed download instead of saving a ZIP that is missing files.
- No `Content-Length` and no resume. The web submits a real form so the browser
  saves the response.
