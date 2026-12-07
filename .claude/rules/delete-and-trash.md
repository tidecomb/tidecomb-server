---
paths:
  - "internal/server/delete.go"
  - "internal/server/trash.go"
  - "internal/trash/**"
  - "web/src/deletefiles.tsx"
---

# Deleting files and the trash

**Deleting** (`internal/server/delete.go`, `internal/trash`): `POST /api/files/delete[/summary]` (selector envelope, batch convention — 200 with a per-file tally) and a strict `DELETE /api/files/{id}` (real status codes, since a lone deliberate delete that was blocked must fail loudly), both through one `deleteOne`.

Bytes go to `<library>/.tc-trash/` mirroring the library-relative path, numeric suffix on collision, names reserved with `O_EXCL` so concurrent deletes cannot collide (the reservation primitive — `Reserve`/`MoveReserved` — lives in `internal/fsmove` beside `MoveOnto`, shared by `internal/trash` and the move action); `permanent` unlinks instead.

The record, its `collection_items` membership and its `library_events` rows all go — a delete is a deliberate act, unlike the scan purge, which must not edit a curated collection.

**On-disk first, then the DB**: the reverse order destroys the record id of a file that still exists, so a rescan re-adds it under a new id and it silently leaves every collection.

An **offline library refuses even a permanent delete** — the unlink is indistinguishable from "already gone", so it would purge records for files on a disconnected drive.

`tidecomb convert` retires into the same trash.

Deletes are deliberately **not** blocked during a scan of the same library (a transient phantom row is the cheaper cost); the tradeoff is in "Deleting files" in `TC-0192` (Architecture and design decisions).

**Trash management** (`internal/server/trash.go`, `internal/trash/manage.go`): `GET /api/libraries/{id}/trash` lists it, `POST .../trash/delete` destroys selected entries by trash-relative path, `DELETE .../trash` empties it — all gated on `canWrite` and refused on an offline library (an unreachable trash is indistinguishable from an empty one).

Surfaced as one **global Trash section on the Libraries page** (`#/settings/libraries`, moved 2026-09-17 from a per-library section — see `TC-0020`), aggregated client-side across every library the caller holds the admin role on by calling the unchanged per-library endpoints in parallel; still not a route of its own — the number a user wants is "what is this costing", which belongs beside the rest of that page's numbers.

Each library's own detail page keeps only a read-only size row linking out to it.

`GET /api/libraries` carries each library's cached `trash_bytes`/`trash_files`/`trash_measured` for exactly this — an instant global total with no trash walk at page load; only opening the list does the (now per-library-parallel) walk.

That cache is re-measured by a scan and by **every server path that changes the trash** (`recordTrash` after a delete, trash delete or empty) **or walks it anyway** (the listing records its totals). Before 2026-10-14 only a scan measured it, so a delete left the section reading "empty" with its Show link hidden until the next scan. Retirements outside these handlers (convert, cut, repair, encode apply) still leave it stale, so the section **must keep offering a live look on a cached zero** ("Check now") — never gate the listing on the cached count.

`trash.List` is the one place that deliberately walks the trash and **must never feed the index** (a trashed file keeps its `csig`, so indexing one makes `reconcileMoves` rewrite a live record onto the trash path); the listing returns capped entries but uncapped `count`/`bytes`.

Client-supplied paths go through `trash.Resolve`, which refuses anything escaping the trash root.

**Restore does not exist and is deliberately deferred** (it needs the staging-directory decision), so everything here is permanent; automatic retention is still deliberately deferred (it is the one maintenance job that destroys user data, so it needs an explicit policy decision rather than a slot on a timer).

See `TC-0020`.
