// Package dateset writes a date tag derived from a file's own modification
// time. It is the one write implementation shared by the "Set date from
// file time" manual action (internal/server/setdate.go) and the scan-time
// backfill for files that have no date tag at all
// (internal/scan/metadata.go, gated by the backfill_date_from_mtime
// setting) — both need the exact same per-kind dispatch, so it lives here
// rather than being duplicated.
//
// It exists as its own package, rather than living on *Server, for the
// same reason internal/tagwriter does: internal/scan cannot import
// internal/server, and this needs to be reachable from both.
//
// Date backfill from mtime is opt-in and resolved per file kind, not per
// library type (`internal/dateset`). When the global
// `backfill_date_from_mtime` setting (off by default, Settings > Libraries) or
// a library's own `backfill_date` override (`""`/`always`/`never`, empty =
// follow the global default, `PATCH /api/libraries/{id}`) says yes, the scan
// metadata phase writes a date tag derived from a file's own mtime into any
// file it extracts that has none — reusing the exact write path
// (`dateset.Apply`) the dashboard's manual "Set date from file time…" action
// already used (`internal/server/setdate.go`).
//
// `dateset.ShouldBackfill` decides per file kind, never a library's `Type` —
// the same separation `config.KindsFor` exists for elsewhere in this codebase:
// an audio-kind file stays unbackfilled by the empty/global-default value
// regardless of its library's type, including one sitting inside an otherwise
// photo/video `mixed` library, because an audio date tag is conventionally
// year-only and a specific date guessed from mtime is more likely wrong than
// useful for an old recording — left for something that can actually look it
// up (a future Plex/Jellyfin-style lookup, not mtime guessing) rather than
// backfilled at all.
//
// An explicit library override (`always`/`never`) still applies uniformly
// regardless of kind. Because scan only re-extracts pending files (the
// change-detection witness), this only ever reaches
// new or changed files going forward — an already-scanned library's existing
// `NULL` dates need the manual `missing=date` bulk action (or `tidecomb scan
// --refresh-all`), not a setting flip. A failed write — the file's tag format
// is not writable by kid3, seen on camera-native `.MOV` footage with no
// metadata box at all (`internal/tagnormalize.Recreate`, added alongside this:
// a fourth self-heal remedy in `tagwriter.WriteNormalizing`'s chain, after
// `Normalize`/`Canonicalize`, for `mp4tags.FormatNone` rather than the
// keys/hybrid/old-iTunes cases those two cover — it needs `remux.Spec.Format:
// "mp4"` explicitly, since `remux.Run`'s own `-f` derived from the source's
// extension would otherwise win and ffmpeg's `mov` muxer, unlike its `mp4`
// muxer, does not synthesize a metadata box from nothing) — is recorded as
// `backfill_failed` (`internal/db/events.go`), retract-on-reverify like
// `media_incomplete` and for the same reason: the file otherwise extracted
// fine, so it stops being pending and an ordinary scan never revisits it to
// re-produce a blanket-cleared row.
package dateset
