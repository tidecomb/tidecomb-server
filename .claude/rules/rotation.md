---
paths:
  - "internal/server/transform.go"
  - "internal/photowrite/orientation.go"
  - "internal/photowrite/irot.go"
---

# Lossless rotation

`POST /api/files/{id}/transform {"rotate": 90|-90|180}` (`TC-0242`) turns a picture by the flag that says how to show it, never its pixels: EXIF `Orientation` for JPEG and PNG (a PNG's `eXIf` chunk), the `irot` property for HEIC. No `jpegtran`-style mode: it cannot be lossless for a picture whose sides are not whole blocks.

- **A HEIC is shown by `irot`, not EXIF.** macOS ImageIO/`sips` and libheif ignore its EXIF orientation. It is still kept in step when present, as is XMP-tiff and the thumbnail's IFD1 copy. 
- **A HEIC's `irot` boxes need not agree, so each is turned by the same amount** (`irot.go` overwrites the box's one byte; exiftool can only set them all to one value). On an iPhone 17 photo one box is shared by the primary image, thumbnail, gain map and other auxiliary images. A portrait one has a second, at 0, on the HDR `tmap` item, whose declared size is the turned one. ImageIO keeps HDR, with the gain map aligned, only while `tmap`'s size after its own `irot` matches the turned picture: turning every box does that, leaving `tmap` alone loses HDR. Read strictly, HEIF applies `tmap`'s `irot` to inputs already turned, so a decoder that composes `tmap` that way would turn the HDR rendition twice; none is known.
- **exiftool first, `irot` last**: a viewer follows `irot`, so a failed exiftool write leaves the picture as it was. Writability is checked before either.
- **Refused, not guessed:** no `irot` (exiftool cannot add the box; encoders write none for an unrotated source), `imir` present (it does not commute with `irot`), a PNG with EXIF in a "Raw profile type" text chunk (exiftool reports it as the file's EXIF; no viewer reads it), CR2 (the preview the server renders does not carry it).
- **A PNG's `eXIf` must precede the image data.** Chromium, Firefox and WebKit draw it turned there; Firefox and WebKit ignore one after `IDAT`, which ffmpeg still honors. exiftool writes it before, and moves a late one. `internal/ffmpegcompat` covers PNG rendering.
- **Dates must not move.** The handler runs `scan.RefreshFile` *before* the write, so an owed backfill uses the old mtime, and `scan.RefreshFileKeepDate` after it. Never re-read with backfill after a rotation.
- **Relative, so never retry or run twice at once:** `lockFile` serializes per file, and `photowrite.Rotate` reads the file back rather than report a finished write as failed.
- **Size often does not change**, so image cache keys carry mtime in nanoseconds (`thumbcache.ParseName` converts back to seconds).
