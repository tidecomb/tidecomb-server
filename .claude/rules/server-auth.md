---
paths:
  - "internal/server/auth.go"
  - "internal/server/lastseen.go"
  - "internal/server/sessions.go"
  - "internal/server/users.go"
  - "internal/server/libraries.go"
  - "internal/server/settings.go"
  - "internal/server/serverinfo.go"
  - "internal/server/tree.go"
  - "internal/server/fsdirs.go"
  - "web/src/folderpicker.tsx"
  - "internal/server/passwordpolicy.go"
  - "internal/passwords/*.go"
  - "internal/db/users.go"
  - "internal/db/settings.go"
  - "web/src/settings.tsx"
---

# Server identity, auth and library management

The tree endpoint (`/api/libraries/{id}/tree?prefix=`) is a **lazy per-level query** over path prefixes (`Store.TreeChildren`, `substr`/`instr` + `GROUP BY`) — never load all paths.

**Server folder picker** (`GET /api/fs/dirs`, the Browse… button beside a library's Path): global-admin only (a per-library admin is refused), **folder names only, never files**, dot folders hidden, links to folders offered under their own path. It lists the server's filesystem, so it is not the tree above. The response carries `parent`, `crumbs` and `roots` so the dashboard never splits a path (Windows builds exist). A read on a dead network mount cannot be interrupted: listings run off the request goroutine with a timeout, and the bounded slots are held until the read really returns. Typing a path stays possible, since an edit may name an offline one.

Per-library opt-out is `libraries.folder_browsing` (`off`|empty, empty = browsable) — a display setting the browse UI reads (web `Sidebar`, Apple `BrowseModel.reload()`) to skip fetching/rendering the tree for a library where it adds nothing (e.g. an Artist/Album music library already covered by field filters), not enforced in `handleTree` itself: the same endpoint backs the move/upload destination picker, a write target rather than browse nav, and turning browsing off must not take that away.

**Server identity** (`TC-0071`): every server mints its own opaque `server_id` on first read (`db.Store.ServerID`, an insert-or-ignore into the `settings` key/value table, race-safe under SQLite's single writer with no lock of its own) and resolves a `server_name` (an operator override in `settings`, falling back to the same `discovery.InstanceName(hostname)` the mDNS instance name already uses).

Both ride `GET /api/version` (also settable via `GET`/`PATCH /api/settings`) so a client — the native mobile clients are the reason this exists — can recognize "this is the same server, at a new address" instead of keying on a URL that an ordinary DHCP lease or a relocated machine can silently change out from under it.

`server_id` is never in the mDNS TXT record: an unauthenticated broadcast channel is not where identity gets confirmed, `GET /api/version` is.

Auth (see `TC-0196` (User access and authentication)): user accounts (`users` table, bcrypt, per-library roles admin/viewer, global-admin flag) with server-side sessions (`sessions` table, random-id `tidecomb_session` cookie; SQLite has no TTL index, so expiry is swept both on open and by the scheduler's `session_sweep`), plus the static bearer token as a machine credential acting as global admin; open only on loopback with no token *and* no users; first admin seeded from `$TIDECOMB_ADMIN_USER`/`$TIDECOMB_ADMIN_PASSWORD`.

Non-admins only see libraries they hold a role on (`identity.canRead`/`canWrite`).

**Sign-in lifetime and last seen** (`TC-0175`, `internal/server/lastseen.go`): a user's session and a default API token expire after a year **without use**. The expiry is rewritten (and the cookie re-sent) at most once a day, and `GET /api/session` always re-sends the cookie. A session with no account (static token, open mode) is **never renewed** and lasts 30 days, or a leaked token's session would stay admin for as long as it is used. "Seen" stamps are coalesced in memory, **never written per request**. A session's id is its credential: listings and revoke use `public_id`.

User management UI/API (`/api/users`) is admin-only; admins can impersonate a user (session-flag based, "View as" in the UI) to see their view.

Library management is in the dashboard now: `GET /api/libraries` (all), admin-only `POST`/`PATCH`/`DELETE /api/libraries[/{id}]` (validated via `config.ValidateLibrary` + a path-exists check), and `POST /api/libraries/{id}/scan` (gated by `canWrite`, not global admin, so per-library admins can scan).

`DeleteLibrary` must purge `library_events` **and `job_runs`** (and, since 2026-09-23, `job_history`) by hand — there is no FK, on purpose.

**Password policy** (`TC-0183`; read `go doc ./internal/passwords` first): `home`/`standard`/`exposed`, minimum 8/12/14 characters and bcrypt cost 10/11/12; every policy refuses >72 bytes, the username and the embedded common list. In force = the stricter of `--password-policy` (a **floor**) and the stored `password_policy` setting; a stored value that cannot be read fails the password write, never falls back weaker. Every place a password is set goes through `newPasswordHash` (or `EnsureAdmin`'s own check, which fails startup) — **never call `db.HashPassword` from a handler**, it hashes at the default cost and skips the policy. Login re-hashes the same password up to the current cost (never down), and the unknown-user dummy compare runs at that cost too; the two must move together or response time tells real usernames from made-up ones.

