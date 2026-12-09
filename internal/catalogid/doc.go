// Package catalogid names the two catalog ids an audio file can carry, the
// tag each is stored under per container, and what a valid id looks like
// (TC-0228, online artwork lookup).
//
// The ids make a repeat lookup exact: a MusicBrainz release-group id goes
// straight to the Cover Art Archive, an iTunes collection id to iTunes'
// /lookup. They are read on scan into the audio subdocument
// (audio.musicbrainz_releasegroup_id, audio.itunes_collection_id), shown in
// a file's raw record only, never a search filter, and written by
// internal/tagwrite. This package holds only names and checks, so the
// writer, the scanner and internal/artlookup agree on them without the
// writer or scanner importing an HTTP client.
//
// **Where the ids go: their own tags, never the comment.** The MusicBrainz id
// uses Picard's tag, the cross-tool convention: ID3 TXXX "MusicBrainz Release
// Group Id", MP4 ----:com.apple.iTunes:MusicBrainz Release Group Id, Vorbis
// MUSICBRAINZ_RELEASEGROUPID. The iTunes id has no cross-tool tag outside
// Apple's own store-purchase atoms (plID/cnID, not to be imitated), so it is
// TIDECOMB_ITUNES_COLLECTION_ID in all three: the TXXX description, the MP4
// freeform name (mean com.apple.iTunes) and the Vorbis key.
//
// ⚠️ **kid3's frame name is not the key it writes, and differs by format.**
// Measured 2026-12-07 on kid3-cli 3.10.x: `set "MusicBrainz Release Group Id"`
// yields Picard's key in mp3 (TXXX) and m4a (freeform), but in flac kid3 maps
// that name to the Vorbis key "MUSICBRAINZ RELEASE GROUP ID", with spaces,
// which Picard does not read. flac needs the literal key as the frame name.
// Frame returns the right name per format; tagwrite's round-trip tests pin it.
// A custom name kid3 does not recognize is written verbatim in all three, which
// is why the iTunes tag needs no per-format spelling.
//
// **Validity is checked on both sides.** A write refuses anything but a
// lowercase UUID (MusicBrainz) or 1-15 digits (iTunes), the same rule
// artlookup applies before sending an id; a value read from a file is
// trimmed, a UUID lower-cased, and an invalid one is not recorded at all, so
// the record never holds an id artlookup would refuse to send.
//
// Only mp3, m4a/m4b and flac carry ids (Supported): those are the formats the
// key mapping was measured on, the same three tagwrite.WriteCover writes.
package catalogid
