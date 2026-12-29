---
paths:
  - "internal/thumbembed/**"
  - "internal/server/thumbnailpick.go"
  - "web/src/thumbnailpicker.tsx"
---

# Video thumbnail picker

**Video thumbnail picker** (`internal/thumbembed`, `internal/server/thumbnailpick.go`, `web/src/thumbnailpicker.tsx`, Apple's `ThumbnailPickerView`, `TC-0109`, `TC-0110`): scrub to a frame, drag a crop box, save — the frame is written into the file as its cover-art stream (`db.VideoMeta.CoverStream`), completing the arc that retired the per-file `thumb_offset` *time* override in favor of the file's embedded cover being the source of truth.

`PUT /api/files/{id}/thumbnail` (`{time, crop}`, `crop` omitted = full frame) is modelled line-for-line on `handleChapterUpdate`'s gate order; `GET .../thumbnail/preview` is the read-only sibling.

**The crop rect is always normalised (0..1), never pixels** — a browser may be playing an HLS transcode at a different resolution than the original — and is **always taken from the native-resolution frame, then scaled to land on exactly 640px long-edge**, never cropped from an already-640-fitted frame, which can silently fall under the tier `renderEmbeddedCover` requires and get discarded.

**Portrait video: the crop is always measured against the displayed, rotation-applied picture, never coded dimensions** — ffmpeg applies the Display Matrix before any `-vf` filter runs, so a ±90/±270 source needs its crop-space width/height swapped (`mediainfo.Tech.Rotation`); both clients read displayed size the same way (`videoWidth`/`videoHeight` on web, `AVPlayerLayer.videoRect` on Apple), never `MediaFile.width`/`height` or an asset's `naturalSize`.

**The cover is written by kid3 on a copy, never by an ffmpeg remux** (`writeCovers` in `covers.go`, shared with rotation and the scan's default thumbnail). A remux rebuilds the container from the parts ffmpeg knows. Measured on FFmpeg 9.1, it lost freeform tags, camera make and model, description, tempo, sort names and XMP, rounded the location, blanked creation dates unless told not to, and added a dead copy of the chapter track. Putting tags back afterwards was tried and kept missing some, so `TestCoverWritesChangeNothingElse` compares everything exiftool and ffprobe read. kid3 exits 0 even when it wrote nothing, so the cover is read back from the copy, before the rename.

**`.mov` cover embedding is refused, not supported** — ffmpeg's "mov" muxer flavor silently drops `attached_pic` streams while the "mp4" flavor refuses a real device `.mov`'s Apple-only companion tracks outright — joining `.mkv` on the allow-list refusal (`.mp4/.m4v/.m4a/.m4b` only); **"Convert to MP4"** (`convert.PlanLossless`, formerly `PlanForMov`, `POST /api/files/movconvert`; `.mov` and, since 2026-09-24, `.mkv`) is the disclosed workaround, a lossless stream-copy remux (first video, every audio and text subtitle stream MP4 can hold) that drops only genuinely unrepresentable streams — and names each one in the plan — rather than re-encoding.

**"Encode…" likewise carries every decodable audio track and every text subtitle** (it used to be `-map 0:a:0? -sn`); what no MP4 can hold is named, stream by stream (`mediainfo.Stream.Line`: `Audio 2: Apple spatial audio (APAC), 4 ch (dropped)`), together with the audio kept (`mediainfo.DropNote`), in the plan row (`indexedDropNote`, rebuilt from the index's `audio_tracks`/`subtitles`) and the result's `notes`; the encode job log opens with a `Streams:` block, one `(encode)`/`(copy)`/`(dropped)` line per stream.

`convert.EncodeFates` (moved from `scan` so smart cut shares it) and `convert.Plan.Fates` are the one per-stream decision each action makes — derive ffmpeg args and notes from them, never separately — see `TC-0155`.

⚠️ **Any check of a rewritten file runs on the temp, before the commit, not after** (`remux.Run`'s `Fixup`, `tagwrite.WriteCovers`' verify): probing for success only after the rename once meant a failed "mov"-flavor write silently replaced the file while still reporting failure to the caller.

**Both clients share one interaction model**: the crop box (and Apple's dashed safe-square guide for its square grid tile) lives directly on the live video/player, drag is free and renders nothing client-side, Save requires the video paused, and **Save exists only inside the confirm sheet a "Preview…" action opens** — Preview always asks the server for the real frame, since the live element can drift from the original under the HLS transcode fallback, and gating Save behind a single confirm step (never a persistent button) is what actually prevents a double-save rather than a dirty-flag convention.

Zoom is a `+`/`−` pair scaling both dimensions from one factor around the box's own center — never free-resize handles, which could distort the 4:3 aspect.

Apple's `ThumbnailPickerView` wraps a bare `AVPlayerLayer`, not `PlatformVideoPlayer`'s controller/view, whose system chrome would fight the crop box for the pointer surface.

**`api.thumbURL`/`api.viewURL` take a required `size` parameter** (`v=<size>` in the URL, read by nobody) so a saved thumbnail's URL changes and every image call site bypasses the browser's 24h HTTP cache — made required rather than optional specifically so the type system, not a grep, proves no call site was missed.

**The web picker's controls are the editors' shared `EditorTransport`** (`player.tsx`: time and Go to left, 20s/1s/0.1s either side of play, volume right), like the chapter and subtitle editors, but with no waveform, since sound doesn't help pick a frame. Its hint is two lines (drag the box; pause then Preview) plus the ⓘ / `?` dialog (`THUMBNAIL_PICKER_SHORTCUTS`).
