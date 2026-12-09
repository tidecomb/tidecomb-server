---
paths:
  - "internal/server/artwork.go"
  - "internal/server/artworkapply.go"
  - "internal/server/artworkrun.go"
  - "internal/server/artworkresults.go"
  - "internal/server/writegate.go"
  - "internal/server/artwork_test.go"
  - "internal/server/audioartwork_test.go"
  - "internal/server/media.go"
  - "internal/tagwrite/tagwrite.go"
  - "internal/tagwrite/cover_test.go"
---

# Audio artwork (`TC-0187`)

**Showing.** An audio file's artwork is its **first embedded picture** (`generateAudioArtwork`, `-map 0:v:0`; ffmpeg's default stream choice also took the first, but that was not a rule). The scan records `audio.has_cover` (present only when true) and **the server answers 404 from the record, with no render, for a scanned audio file without one** (`noEmbeddedArtwork`); an unscanned file is still tried. Clients gate every audio `/thumb` request on the same flag (`hasNoPicture` on web, `MediaFile.hasArtwork` on Apple and Android, minted in one place: `ApiProvider.artwork`), so a track without artwork, which is most of a real library, costs nothing and logs nothing. **An index scanned before `has_cover` existed shows no art until "Rebuild all metadata" has run** (`docs/user/scanning.md`); that is the price of trusting the record. No sidecar art (`folder.jpg`): measured on the real server, none exists there.

**Setting** (`PUT /api/files/{id}/artwork`, `handleArtworkSet`, `tagwrite.WriteCover`). The body is the raw picture and **the bytes sent are the bytes embedded**: no resize, no re-encode, content-sniffed (never `Content-Type` or a name), checked **by format name** because any linked package may register another decoder. mp3, m4a/m4b and flac only (`tagwrite.CoverSupported`); every other extension is 415 before the body is read.

⚠️ **kid3's `set picture` is not type-aware**: it removes the **first** picture frame, whatever its type, and appends the new one **last**, typed front (measured 2026-11-14, kid3-cli 3.10.1, mp3/m4a/flac). On `[back, front]` it replaced the back cover and left two fronts. So the handler **refuses a file with two or more pictures (409, unchanged)** and `WriteCover` documents that it must only be called on zero or one. Do not "fix" this by trying to be clever with the order; the options on the table are an own ID3/MP4/FLAC picture writer (risk) or leaving exactly one picture (loses data).

**One core, two callers.** The gates are `writeAccess`/`coverKind`/`coverWritable` (write role; audio, format, kid3; offline, trash, writable mount, two-picture refusal; `writegate.go`) and the write is `embedCover`. Online artwork lookup's apply (`artworkapply.go`, TC-0228) calls the same functions, never the HTTP route, so a gate added here applies to both. So do its bulk run and the Album art page's "Apply chosen" (`artworkrun.go`, `artworkresults.go`), per file through `applyCandidate`; a bulk run skips a file that has a picture, an explicit choice replaces it (the one-file rule).

The write **always takes the protected route** (`writeViaCopyStep`: copy, tag the copy, verify the copy, atomic rename), never an in-place overwrite: a picture outgrows any tag padding, so the file is rewritten whole. `verify` runs on the copy **before** it replaces the original, because kid3 exits 0 and prints nothing even when it wrote nothing. The image path goes inside kid3's command string, so it is server-generated and refused if it holds a quote, backslash or newline. Tags, rating, the ID3 version (2.3 stays 2.3) and the decoded audio (md5) are unchanged.

⚠️ **The thumbnail cache key is mtime (whole seconds) + file size, and an artwork replacement usually leaves the FILE the same size** (kid3 absorbs the picture into the tag padding). Two changes inside one second can serve the earlier cached thumbnail. Existing property of every write path; tests wait a second between writes. Do not widen the key without teaching `thumbcache.ParseName` (see `hover-preview.md`).

Out of scope on purpose: generating art (fetching it is online artwork lookup, off unless an admin turns it on: `artwork-lookup.md`), removing it (no DELETE), ogg/opus/wav/wma/aac writers, a picker in a client, bulk set for an album.
