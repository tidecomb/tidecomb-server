---
paths:
  - "internal/artlookup/**"
  - "internal/catalogid/**"
  - "internal/server/artwork*.go"
  - "internal/db/artworklookup*.go"
  - "web/src/artwork*"
  - "docs/user/artwork-lookup.md"
---

# Online artwork lookup (`TC-0228`)

The server's only network integration besides Setup's downloads: it looks up album artwork, and the album, genre and year
that go with it, in iTunes and MusicBrainz / the Cover Art Archive, and applies what it finds through the ordinary write
paths. The user-facing contract, including **what is sent and to which hosts**, is `docs/user/artwork-lookup.md`; the
client, allow-list, limiter and matching invariants are `go doc ./internal/artlookup`; the id tags are
`go doc ./internal/catalogid`. Writing pictures shares its gates with `PUT /artwork` (`audio-artwork.md`).

**Off by default, and nothing runs on its own.** `artwork_lookup_enabled` is unset on a new server. Every handler reaches
the one `artlookup.Client` only through `(*Server).artworkLookup` (`internal/server/artworklookup.go`), which reads the
switch **on every call** (409 while off) and refuses a fill outside the admin's ceiling (422); routes call it **after**
their own `canWrite`. A bulk run re-reads the switch and the ceiling **before every group** (`lookupAllowed`): off stops
the run, a narrowed ceiling narrows the rest. No scan, scheduler job or maintenance pass may call the client;
`artwork_prune` is local housekeeping (expired and over-cap rows), not a lookup. `TestArtworkLookupOffSendsNothing` proves
the off state with a recording transport; keep it.

**What is sent and where is a privacy decision, not a code change.** The allow-list (`artlookup.AllowedHosts`) and the
list of what is sent (`artlookup.Sent`) are quoted by `GET /api/setup`, `GET /api/integrations`, the Setup section, the
Album art page while off, the README's "Nothing phones home", `docs/user/artwork-lookup.md` and the site's privacy page.
Widening either means updating every one of those in the same change, and the README's grep line
(`grep -rln 'http.Client\|http.Get' internal/` returns exactly `internal/setup/install.go` and
`internal/artlookup/client.go`) must stay true.

**Rate limits are the process's** (one limiter per host, shared by every run and one-file lookup; one bulk run at a time,
server-wide). A catalog refusal past the backoff **stops** a run (`rateLimitStop`: names the catalog, says to run again
later), never fails it or retries in a loop, and a one-file lookup answers 429 with nothing changed.

**Apply.** One file and bulk both write per file through `applyCandidate` (`artworkapply.go`) with the record guard
(`guardDiff`: the record must not have moved between read and write; a trip is a 500 carrying `guard` and `wrote`).
Candidates reach a client as signed, file-bound refs that expire after `candidateRefTTL`, so a client cannot apply a URL
of its own. Fill rules: a missing or placeholder value (`match.go`'s placeholder lists) is filled; a present one only when
the caller lists it in `replace`. **An automatic apply never replaces** (`replace: []`), **a bulk run never replaces a
picture** (it looks up art-less files only, `has_cover = 0`), and an explicit choice (one-file Use this, Album art's
Apply chosen) may replace both. Catalog ids go in their own tags (`internal/catalogid`), never the comment.

**Results are control-plane, per file, expiring.** `artwork_lookups` (`internal/db/artworklookups.go`) is `CREATE TABLE IF
NOT EXISTS` and never touched by a `user_version` bump. Rows belong to files, not users or runs: each file is in at most
one row (a newer lookup replaces it), anyone who can write the library sees and decides it, and each row has its own
`expires_at` (admin's `artwork_lookup_keep_days`, 7, 1-90; changing it re-times existing rows) under a 20,000-file cap.
Each row keeps its run's `fill` (`''` = not recorded) and Apply chosen is narrowed to it, except fields named in `replace` (`rowWants`, mirrored by `rowFill`; `trackChanges` mirrors `changes`). A group only partly written is split: the files missed get their own row, never `applied`. A bulk run leaves out files that have a row unless "Look these up again" (the summary's `looked_up_rows` says where they are); a one-file lookup answers from the row unless
`?fresh=1`. Clear by tab is `?state=` across every library the caller writes (not the page's library filter).

**Custom search** (`artworksearch.go`, `Lookup.Manual`, `artworksearch.tsx`): typed text, one named source, never written
to a file and never auto-applied. On a row it only **appends** (apply refers to candidates by index) and dedupes by
release, not by name, so the other catalog's cover of the same album stays. MusicBrainz is album-only.
A failed lookup is a `nothing` row with `error`: visible and searchable, **not** counted as looked up. `Lookup.Group` tries
the title when no album match is confident, and `Pick` never auto-applies what that found.

**Decisions on Album art.** One pick per row (a cover, or "None of these" = `NO_COVER`) and one button; rows have no
Apply or Skip of their own. A reload drops only picks their row has no use for (`keptPicks`): never clear them all.

**Web** (also governed by `frontend.md`). Entries: the file page's Tools › Artwork Lookup… (`artworklookupdialog.tsx`)
and the selection bar's Artwork Lookup…, routed by `routeLookup` (exactly one audio file opens the one-file dialog, more
open the bulk run, `artworklookupmany.tsx`). Both are **absent** unless `/api/version` lists `artwork.lookup` and
`GET /api/integrations` says on (`useArtworkLookup`). **Tools › Album art** (`artworkresults.tsx`,
`#/tools/artwork[?run=&rows=&state=&library=&page=&from=]`, the duplicate finder's `dup-group` cards and `.selection-bar`) and its
sidebar entry show **while off too** (`useArtworkFeature`), explaining the feature with no results request: it is how the
feature is found. Pure rules live in `artworklookup.ts` and are asserted in node:
- **Tiers are compared by the server's `tier` label, never by score** (`qualifies`), and only the server's first
  candidate is considered for auto-apply (`autoPick`); if it does not qualify, the list shows.
- Choices are remembered per user as the **unticked** fill fields (so a field the admin allows later starts ticked):
  `tc-artwork-lookup:one:{username}` (default Always ask), `tc-artwork-lookup:many:{username}` (default Exact),
  `tc-artwork-lookup:replace:{username}` (Album art's Replace existing, off by default, inside the admin's fill).
- Candidate covers are the catalogs' own `thumb_url`s loaded by the browser (`referrerPolicy=no-referrer`), so they add
  no `thumbURL` caller; the docs state that the browser contacts the image hosts. The page CSP's `img-src` is built from `artlookup.ImageHosts`; a new image host (or redirect hop) goes there, or
  its covers draw broken. The files' current covers on Album art
  go through `GridThumb`, the one gated audio caller.
- The sidebar's to-review count (`useArtworkReviewCount`) is read on mount and on the `tc-artwork-results` window event
  (a run's end, a decision), **never polled**; the bulk dialog polls status while a run is going, and `watchArtworkRun` takes over if it is closed first. The browse and
  collection lists re-read their art-less tracks on the same event (`useArtworkRefresh`), in place, never by reloading.
- Album art's "would fill" preview mirrors the server's placeholder lists (`isPlaceholderAlbum`/`isPlaceholderGenre`):
  a drift shows a wrong preview, never a wrong write. Change both together.

**Native clients** have no Artwork Lookup yet (backlog item `TC-0232`); `openapi.yaml` (`/integrations`, `/artwork/…`)
is what they will be built against.
