// Package mp4tags reads iTunes-style metadata atoms (moov.udta.meta.ilst)
// from MP4 containers. A native parser is required because ffmpeg's mov
// demuxer does not expose the 'rate' (star rating) atom.
//
// `internal/mp4tags` exists because ffprobe cannot see the MP4 `rate` (star
// rating) atom — do not "simplify" extraction to ffprobe-only. m4a/m4b are MP4
// containers and use the same parser and rating convention as video. A kid3
// tag write is not always in place, and the difference is measurable. TagLib
// only overwrites the tags where the file has padding beside them; it parks ~1
// KB of it there the first time it writes a file, and before that (or when an
// edit outgrows it) it shifts every byte after the tags instead — so storing a
// star rating rewrote 7.9 MB of a 17-second clip, and would rewrite gigabytes
// of a film.
//
// An interrupted rewrite leaves a `moov` whose sample tables are perfect and
// media data that ends early, which every header-level check (ffprobe, a tag
// round-trip) reports as healthy; `mp4tags.MissingBytes` measures how far the
// declared box chain overruns the file, and `runKid3` checks it both before
// and after the write — before, so a file some interrupted copy truncated long
// ago is refused as `ErrIncomplete` ("already incomplete, restore it") instead
// of being written and then blamed on the edit; after, so a write that
// genuinely tore is `ErrTorn`.
//
// That distinction is what keeps the `write_torn` event and its alert meaning
// "this storage is losing writes right now", and `tagwrite.WriteSafe` routes
// only the resizing writes through a copy + atomic rename, keeping the
// steady-state edit as fast as it was. The routing is unconditional — deciding
// costs 27us regardless of file size, so there is nothing to weigh against
// losing a video; the server-wide `always_copy_tag_writes` setting (off by
// default, Settings > Libraries, `GET`/`PATCH /api/settings`) only escalates
// to copying the writes that cannot move media, for storage that is actively
// losing writes.
//
// A write that can move media must never be made to the original file: cut
// short, it truncates the video. `tagwrite` decides that for tag edits (above);
// `chapterwrite` and `subwrite` go through `internal/remux` (temp + rename), as does
// `tagnormalize` where it needs a new container; its usual rewrite and a cover
// (`thumbembed`) go through `tagwrite`'s copy, Repair file through a copy, `photowrite` through exiftool's
// `-overwrite_original`, and `photoconvert` writes a new file and trashes the
// original. See `TC-0029`.
//
// An ffmpeg remux writes the container again from the parts ffmpeg knows and
// silently loses the rest: the rating, freeform tags, camera, description, XMP,
// the exact location. So `remux.Run` calls `CarryMetadata` on every MP4 it makes
// from another, which puts the original's metadata boxes into the copy whole;
// a caller doesn't put tags back one at a time (TC-0255, TC-0256). A
// remux also drops or damages tracks ffmpeg cannot write (a camera's telemetry, a
// phone's motion data) and what is stored per track, so adding or removing a
// track, which chapter and subtitle edits are, has ffmpeg write only the new one
// and joins it to the original's own boxes: `EditTracks`, through
// `remux.Spec.Tracks`. A
// writer that only changes tags or the cover should not remux at all:
// `StandardizeTags` turns QuickTime keys into named atoms by rewriting `moov`.
//
// Overwriting a few bytes with as many others is different: nothing moves and
// the file keeps its length. Two writers do that in place, to turn a picture:
// `Turn.WriteTo` here (a video's display matrix, and the count of turns in
// ftyp) and `photowrite`'s irot.go (a HEIC's `irot`). `Turn.WriteTo` syncs,
// reads back and restores the original bytes on failure; `MissingBytes` cannot
// judge it, because the length never changes. Don't add a third writer that
// changes a length.
//
// `ftyp`'s minor version is informational. Its top two bits count quarter
// turns, so that `scan.ContentSignature`, which samples only the ends of a
// file, changes when a matrix in between does. The native clients decide what
// to re-download by that signature and compute it themselves, so the signature
// cannot change instead.
package mp4tags
