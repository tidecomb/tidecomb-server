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
// `tagwrite` is the only writer that touches the original file's bytes —
// `chapterwrite`/`tagnormalize` go through `internal/remux` (temp + rename),
// `photowrite` through exiftool's `-overwrite_original`, `photoconvert` writes
// a new file and trashes the original — so keep it that way rather than adding
// a second in-place writer. See
// `TC-0029`.
package mp4tags
