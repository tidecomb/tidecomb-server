---
paths:
  - "internal/server/transform.go"
  - "internal/photowrite/orientation.go"
  - "internal/photowrite/irot.go"
  - "internal/mp4tags/turn.go"
  - "internal/thumbembed/turn.go"
---

# Lossless rotation

`POST /api/files/{id}/transform {"rotate": 90|-90|180}` (`TC-0242`) turns a picture by the flag that says how to show it, never its pixels: EXIF `Orientation` for JPEG and PNG (a PNG's `eXIf` chunk), the `irot` property for HEIC, the display matrix for an MP4, M4V or MOV video. No `jpegtran`-style mode: it cannot be lossless for a picture whose sides are not whole blocks.

- **A HEIC is shown by `irot`, not EXIF.** macOS ImageIO/`sips` and libheif ignore its EXIF orientation. It is still kept in step when present, as is XMP-tiff and the thumbnail's IFD1 copy. 
- **A HEIC's `irot` boxes need not agree, so each is turned by the same amount** (`irot.go` overwrites the box's one byte; exiftool can only set them all to one value). On an iPhone 17 photo one box is shared by the primary image, thumbnail, gain map and other auxiliary images. A portrait one has a second, at 0, on the HDR `tmap` item, whose declared size is the turned one. ImageIO keeps HDR, with the gain map aligned, only while `tmap`'s size after its own `irot` matches the turned picture: turning every box does that, leaving `tmap` alone loses HDR. Read strictly, HEIF applies `tmap`'s `irot` to inputs already turned, so a decoder that composes `tmap` that way would turn the HDR rendition twice; none is known.
- **exiftool first, `irot` last**: a viewer follows `irot`, so a failed exiftool write leaves the picture as it was. Writability is checked before either.
- **Refused, not guessed:** no `irot` (exiftool cannot add the box; encoders write none for an unrotated source), `imir` present (it does not commute with `irot`), a PNG with EXIF in a "Raw profile type" text chunk (exiftool reports it as the file's EXIF; no viewer reads it), CR2 (the preview the server renders does not carry it).
- **A PNG's `eXIf` must precede the image data.** Chromium, Firefox and WebKit draw it turned there; Firefox and WebKit ignore one after `IDAT`, which ffmpeg still honors. exiftool writes it before, and moves a late one. `internal/ffmpegcompat` covers PNG rendering.
- **Dates must not move.** The handler runs `scan.RefreshFile` *before* the write, so an owed backfill uses the old mtime, and `scan.RefreshFileKeepDate` after it. Never re-read with backfill after a rotation.
- **Relative, so never retry or run twice at once:** `lockFile` serializes per file, and `photowrite.Rotate` reads the file back rather than report a finished write as failed.
- **A tag edit takes `lockFile` too** (`writeTagPatch`): a cover rotation renames a copy into place, which would undo a rating written meanwhile. The other writers do not take it.
- **Size often does not change**, so image cache keys carry mtime in nanoseconds (`thumbcache.ParseName` converts back to seconds).

## Video

- **`mp4tags.Turn` is the one patch**, planned from the original and holding values, not offsets, so it can be written to the file, to a copy or to a remux. Every `vide` track is turned except the pictures of a chapter track. The picture's top left corner stays where it was, so four turns restore the file byte for byte.
- **Two write paths.** No cover, and every `.mov`: in place (`Turn.WriteTo`: `ftyp`, sync, matrix, sync, read back, restore on failure; through `replaceViaCopy` when `always_copy_tag_writes` is on). An MP4 or M4V with a cover: `thumbembed.TurnCovers`, one remux with the patch in its `Fixup`. Never remux first and patch after: a failure in between leaves the cover turned and the video not. **Never remux a `.mov`**: ffmpeg drops its cover.
- **`csig` must change with the turn**, or the native clients never re-download: with `moov` larger than its 64 KiB sample the matrix is invisible to it. The turn is therefore counted in the top two bits of `ftyp`'s minor version. A file with no `ftyp` is refused unless its matrix lies inside a sample.
- **An unusable matrix (singular, all zeros) counts as unrotated and is replaced**, so Rotate also fixes one. Scaled or skewed is refused: it may be meant. So is a rotation in `mvhd`, which applies on top of the track's.
- **The cover remux has to put things back.** By default ffmpeg drops creation dates (hence the explicit `-map_metadata 0`), `rate`, every freeform tag and the exact location, and carries the old chapter track along as a dead data track, one more per turn. `restoreTags` compares the result with the original and fails, before the rename, rather than lose a tag. The thumbnail picker's `Apply` shares the remux but not these repairs.
- **A chapter track's pictures read as covers** in ffprobe. `mp4tags.CoverCount` counts the real ones (`covr`); when the two differ the file is patched in place, with the note.
- **Live HLS sessions for the file are dropped** (`fallbacks.drop`): they hold segments, and a copy-or-encode plan, from before the turn.
- Validate and Repair do not look at rotation, on purpose: a wrong but valid one can only be seen.
