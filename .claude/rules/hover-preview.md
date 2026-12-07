---
paths:
  - "internal/hoverframes/**"
  - "internal/server/hoverpreview.go"
  - "internal/thumbcache/**"
  - "web/src/components.tsx"
---

# Video hover-preview slideshow

**Video hover-preview slideshow** (`internal/hoverframes`, `internal/server/hoverpreview.go`, `TC-0118`): hovering (web/Mac) or long-pressing (iPad/iPhone) a video grid tile plays a short slideshow of frames sampled across the clip via `GET /files/{id}/preview/{n}`, reverting to the poster tile on exit.

**`internal/hoverframes.Offsets(duration, count)` is a pure function owning the entire sampling ladder** (`margin = min(20s, 0.10 x duration)`, frames spaced evenly between the two margins) — no client does duration arithmetic, and the count is always exactly the library's configured `hover_preview_frames` for any duration at or above 2s.

Four library columns (`hover_preview`, `_frames`, `_width`, `_interval_ms`, the `0`-means-built-in convention) gate/configure it per library, forced off server-side for photo/audio.

**Hover frames are their own `thumbcache` kind** (`"hover"`, `hover<w>-<id>-<mtime>-<size>-<t>.jpg`) with a shorter 14-day cold age and a continuously-enforced separate byte cap (`hover_cache_max_bytes`, default 2GiB, `maybeEnforceHoverCap`) — not merely aged, since "grows only with use" was explicitly rejected as a bound.

⚠️ **A new cache-name shape is not done until it round-trips through `thumbcache.ParseName` in a test** — that function's own doc comment records this exact mistake happening twice already (an unrecognised name is silently never evicted), and this feature is the third time the key changed.

Rendering is bounded (`DefaultConvertWorkers()`-sized semaphore, `nice.CommandContext`, 503+`Retry-After` on saturation) so a grid hover sweep cannot flood ffmpeg. **A 503 on a frame means "busy", never "broken"** (`TC-0183`): `useHoverPreview` probes a failed frame (`probeBusy`, `web/src/busyretry.ts`) and reloads it after `Retry-After` while the hover lasts; only a permanent answer marks it failed. Treating the 503 as failed froze the tile (frame 0 dead for the tile's life) whenever the pointer reached it while the previous tile's frames were rendering. **Leaving a tile cancels its unfinished frames** (src removed, probe aborted), which the server sees as a cancelled render (quiet, not an error) and which is what frees the slots for the next tile.

The web grid's own `useHoverPreview` hook (`web/src/components.tsx`) preloads every frame including 0 and gates the visible overlay on `frame 0`'s `decode()` resolving — **never render the overlay before that**, or an undecoded `<img>` paints its own black background over the poster — and **only the interval may ever advance a frame**, never a preload's own completion (a real, shipped-then-fixed bug: on a fast/local server every preload resolves within milliseconds of the others).

A client-local (i) toggle beside the grid-size stepper (`tc-grid-info:{scopeKey}`, default on) shows/hides each tile's filename+duration/rating caption, hiding it with `visibility: hidden` (not unmount) while the slideshow plays so a pointer sweeping the grid never reflows tile heights — toggling the setting itself does unmount, since that reflow is a one-time deliberate click rather than a per-hover one.

See `TC-0118` (Video hover preview: the ladder, the cache, and the web grid) for the full rationale, and `TC-0117` (Video hover preview: the Apple client) for the Apple client's own frame loader and gesture claim.
