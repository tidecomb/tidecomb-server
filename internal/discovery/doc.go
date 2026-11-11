// Package discovery advertises a running server over multicast DNS so that
// native clients can find it without the user typing an IP address.
//
// The advertised record is shared with the macOS app bundle, which publishes
// it through Apple's Bonjour APIs rather than this package (see
// packaging/macos/TidecombApp). Keep the two in sync; this comment is the
// specification both follow:
//
//   - service type `_tidecomb._tcp`, domain `local.`
//   - instance name: the server's host name (UTF-8, at most 63 bytes)
//   - host record `<host>-tidecomb.local.`, never the machine's own name (below)
//   - port: the port the server actually listens on
//   - TXT `api`: the API contract version, as `GET /api/version`'s `api_version`
//   - TXT `path`: base path of the JSON API, `/api`
//   - TXT `proto`: `http` (there is no built-in TLS; a reverse proxy terminates it)
//
// TXT values are display hints only. The record is unauthenticated, so a client
// must confirm what it found with `GET /api/version` and check its `service`
// field before trusting anything.
//
// Only one responder may advertise a given server. The macOS wrapper therefore
// starts its child with --announce=false: two responders publishing the same
// instance name produce duplicate browse results and needless name conflicts.
//
// Discovery (`internal/discovery`): `tidecomb serve` advertises `_tidecomb._tcp` over mDNS
// so native clients find the server without a typed-in address; `--announce`
// follows the listen address (on for routable, off for loopback). The macOS
// app publishes the same record through Apple's Bonjour instead and therefore
// always starts its child with `--announce=false` (two responders on one
// server collide).
//
// The published host record is namespaced `<host>-tidecomb.local`, never
// `<host>.local`: mDNSResponder/Avahi already own the machine's name, and
// losing that conflict renames the user's machine persistently.
// `discovery.HostLabel` enforces this; never pass an empty `Options.Host`. The
// container opts out (`--announce=false` in the `Dockerfile`) because
// multicast does not cross Docker's bridge network. `tidecomb serve` now has a real
// signal handler + `http.Server.Shutdown` so the responder can send mDNS
// goodbye packets — an abrupt exit leaves clients offering a dead server from
// cache.
//
// An admin can also switch advertising off from Settings > Server
// (`announce_enabled`, `GET`/`PATCH /api/settings`, `internal/db/settings.go`)
// — the one exception to that page's read-only rule (see the Settings > Server
// paragraph in package metrics), following `metrics_enabled`'s narrow-only
// asymmetry: the setting can only turn advertising off, never on where
// `--announce`/the container/the macOS wrapper say no, so the flag stays the
// ceiling a compose file still fully describes.
//
// `*Server`, not `serve.go`, now owns the responder's live `io.Closer`
// (`internal/server/announce.go`, next to `scans`/`converts`/`maint`) so the
// toggle applies without a restart and `Server.Close()` still sends the
// goodbye packet; `serve.go` only resolves the flag-decided ceiling and the
// instance/host/port/TXT to advertise, handed in as `server.AnnounceOptions`.
// `AnnounceOptions.External` (`--announced-externally`, `announce_external` in
// the API) is orthogonal to all of that — it never changes whether this
// responder runs, only what Settings > Server reports when it doesn't: the
// macOS app passes it because its wrapper is the one actually advertising
// (through Apple's Bonjour API), so `announce_available` being false there
// must not read as "not discoverable", and must especially not prompt a user
// to set `--announce`, which would start a second responder fighting the
// wrapper's.
//
// Windows has no wrapper of its own — `packaging/windows` runs `tidecomb.exe serve`
// directly, so it is a bare-metal host like Linux, not a third special case:
// no `--announce=false`, no `--announced-externally`, same loopback-default
// heuristic (and today's `start.bat` never passes `--addr`, so a stock Windows
// install is loopback-only and does not advertise until an operator opts into
// a routable `--addr`, same as any other host). What is untested there is
// whether `discovery.Advertise`'s raw `net.ListenUDP` on port 5353
// (`internal/discovery`, via `github.com/brutella/dnssd`) actually succeeds —
// Windows' own DNS Client service is known to answer mDNS queries for the
// local hostname on some versions and may already hold that port.
//
// `handleSettings` now reports `announce_active`/`announce_error`
// (`internal/server/announce.go`'s `announceStatus`) precisely so a failure
// like that shows up on Settings > Server instead of only in the log —
// `announce_enabled && announce_available` says advertising is permitted,
// `announce_active` says it is actually running, and they can legitimately
// disagree.
package discovery
