// Package artlookup finds album artwork, and the album, genre and year that
// go with it, in public music catalogs: Apple's iTunes Search API, and
// MusicBrainz with the Cover Art Archive. It is the server half of online
// artwork lookup (TC-0228), ported from the companion CLI that proved the
// matching on a real library (TC-0226). It decides nothing about files:
// callers pass it text (or a stored catalog id) and get ranked candidates
// and checked pictures back; writing them is the caller's, through the
// server's usual write paths.
//
// # Invariants
//
//   - It is the only outbound HTTP client in internal/ besides
//     internal/setup's installer, and like that one it is off by default:
//     nothing in this package runs unless a caller asks, and the server
//     only asks after a global admin has turned lookups on (TC-0009: nothing
//     is fetched until an admin turns it on). No scan, scheduler job or
//     maintenance pass calls it. The server holds one Client, and its
//     handlers reach it only through the gate in
//     internal/server/artworklookup.go, which reads the switch on every
//     call and answers 409 while it is off; a server test with a recording
//     Config.Transport proves nothing is sent then.
//
//   - Every request, and every redirect hop, passes the allow-list in the
//     transport (guard) before anything reaches the network: https only,
//     port 443, no credentials in the URL, GET only, and a host among
//     itunes.apple.com, *.mzstatic.com (Apple's images), musicbrainz.org,
//     coverartarchive.org, archive.org and *.archive.org (where the Cover
//     Art Archive keeps its images). A host anywhere else is refused with
//     ErrHostNotAllowed, also when a catalog redirects to it. Widening the
//     list is a privacy decision, not a code change: the docs and the Setup
//     page name these hosts.
//
//   - What is sent is the artist, album and title text of what is being
//     looked up (from its tags, or typed by the user for a custom search,
//     Lookup.Manual, which asks the one source named), or a catalog id (an iTunes collection id, all digits, or a
//     MusicBrainz release-group id, a UUID; anything else is not sent), and
//     nothing else: no server id or name, no user, no path, no cookie (the
//     client has no jar), no Referer. The guard replaces every header with
//     the User-Agent "tidecomb/<version> ( <source URL> )", the form
//     MusicBrainz asks clients for, plus Accept. AllowedHosts and Sent are
//     these two lists as clients and docs quote them.
//
//   - The rate limits are the server's, not a run's. One limiter per host
//     group lives for the whole process (processLimits), shared by every
//     Client from New: iTunes one request every 3 s (its published "about
//     20 a minute"), mzstatic 1 s, MusicBrainz, the Cover Art Archive and
//     archive.org 1.1 s each. The intervals are not configurable, since the
//     limits are per IP and nothing a caller knows makes a faster pace safe.
//     A refusal (403, which is how iTunes says it, 429 or 503) holds that
//     host for its Retry-After, else 30, 60, then 120 s, while other hosts
//     carry on; still refused after that, the request fails with a
//     RateLimitError (errors.Is ErrRateLimited), which a run turns into a
//     clean stop, never a retry loop.
//
//   - A picture is checked before anyone uses it (CheckPicture): JPEG or PNG
//     by content, at most 10 MiB and 6000 px, at least 200 px. The bytes
//     downloaded are the bytes to embed; nothing re-encodes them.
//
// # Matching
//
// Scores fall into steps: ScoreExact (exact artist and album after
// Normalize; also a candidate resolved from a stored id), ScoreEdition and
// ScoreSingle (exact once edition notes are dropped; an exact artist + title
// on the artist's own album, EP or single), ScoreLoose (an exact title only
// on a compilation), then a continuous "similar" score below. The auto-apply
// Tier constants are named by step, with BestFloor under TierBest. Among
// equal scores: studio album, EP, single, compilation; a plain edition before
// a deluxe one; then catalog order (iTunes before MusicBrainz). An empty or
// placeholder album ("Unknown Album", IsPlaceholder) makes a track a single,
// looked up by artist + title; a placeholder artist counts as none, and with
// no artist nothing is sent at all (Result.Skipped).
//
// Lookup.Group is a bulk run's: stored ids first, text only when none
// resolves; iTunes first and MusicBrainz only when iTunes has no confident
// album match. Lookup.File is the single-file dialog's: ids, the album search
// when the album is real, and the song search, merged, since the album tag
// may be what is wrong. A Lookup is one run's (it caches an iTunes artist's
// discography); a Client is shared.
//
// Genre comes from iTunes only (primaryGenreName); MusicBrainz candidates
// carry none. Year is the release's (iTunes releaseDate, MusicBrainz
// first-release-date), which for a reissue is the reissue's.
//
// Tests never touch the network: they hand newClient a fake inner transport,
// which only allowed requests reach, and a fake clock. The live test
// (go test -tags live -run TestLive ./internal/artlookup) contacts the real
// catalogs with one public album, by text and by id, and is run by hand.
package artlookup
