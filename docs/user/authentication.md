# Authentication & access

How to log in and call the API.

## The model in one paragraph

There are two kinds of credentials. **User accounts** (username +
password, stored bcrypt-hashed in the database) are for people: each account
is either a global **admin** or holds a per-library role — **admin** or
**read-only (viewer)** — and sees only the libraries it has a role for.
The **API token** (a static string, same as before) is for
scripts/automation: it acts as a global admin and is sent as a bearer
header. Browser logins get a **server-side session**: the cookie holds
only a random session id, so individual sessions can be revoked
(logout, password reset, user deletion).

## Roles

- **Global admin** (`admin` flag on the account): full access to every
  library, plus the Admin page — create/delete users, set passwords,
  toggle admin, and assign per-library roles.
- **Library admin** (`roles: {<library>: "admin"}`): may change that
  library's files: edit metadata, upload, organize, move and delete.
- **Read-only / viewer** (`roles: {<library>: "viewer"}`): browse,
  search, and stream that library.
- **No role on a library** = the library is invisible: it is absent
  from `/api/libraries`, excluded from search, its tree returns 403,
  and its files return 404.

Scope note: the Admin (Users) page manages users, credentials, and
user-to-library role mappings only. Library definitions (paths, types,
`structure`) are managed on the separate Settings > Libraries page —
admin-only for add/edit/remove/scan — and stored in the database. The
database *path* itself is the one thing that cannot live in the database
(`--db-path` / `$TIDECOMB_DB_PATH`).

Collections are shared separately from libraries. The account that created
one is its owner (a global admin counts as owner too), and it can be shared
with other accounts as **viewer** or **admin**.

A **device token** is for uploading from one device. It is tied to one
library its creator can write to, and can upload to it but not stream,
change or delete what is there.

## Configuring credentials

- **API token**: `--token` flag on `tidecomb serve` or `$TIDECOMB_TOKEN` (as
  before).
- **Bootstrap admin**: when the `users` table is **empty**, `tidecomb serve`
  seeds one admin account from `$TIDECOMB_ADMIN_USER` / `$TIDECOMB_ADMIN_PASSWORD`
  (the compose file sets these — change them). Once any user exists the
  variables are ignored, so a stale env var can never overwrite a changed
  password. Locked out with no admin left? Delete the rows in the `users`
  table and restart with the env vars set.

Auth is **required whenever a token is configured or any user account
exists**. With neither, auth is disabled — and that is only allowed on
loopback (`tidecomb serve` refuses to start non-loopback without
credentials). The `task run` host-dev flow therefore stays login-free
until you create a user in that database. Creating the first account is the
moment that ends: the dashboard signs out and shows the sign-in page with the new
username filled in, because the open session it was running in no longer works.

## Logging in (browser)

1. Open the dashboard; you get the login screen.
2. Sign in with username + password (or "Sign in with an API token"
   for the legacy token flow).
3. The server creates a session document and sets an `tidecomb_session`
   cookie (`HttpOnly`, `SameSite=Strict`). The cookie is what
   lets `<video>`/`<img>` element requests authenticate. It contains a
   random id only — never the password or token.

## How long a sign-in lasts

A browser or app stays signed in until it goes a year without being used.
Each day of use starts the year again. A sign-in made with the API token
lasts 30 days, used or not.

API tokens created without a number of days follow the same one-year rule.
A token created with `days` expires on that date.

**Settings › Users** shows when each account last signed in and was last
seen, and lists the signed-in devices, where an administrator can sign any
of them out. The times are saved to disk about once a day, so after a crash
"last seen" can be up to a day behind.

Each line in that list is one sign-in, not one device: signing in again
without signing out first adds another. A sign-in from before the server
recorded these details shows "unknown" and "never" until it is next used.

For each sign-in the server stores, in its own database:

- when it was made, when it was last used and when it expires;
- the client's network address, as of the sign-in or the last daily renewal;
- the client's `User-Agent`, which names the browser or app.

This is shown to administrators only. Signing out or revoking deletes it, and
expired sign-ins are removed by daily maintenance. Each account's last
sign-in and last seen times stay until the account is deleted.

Sign out from the account menu (top right); it deletes the session
server-side. The menu also has self-service **change password**, which
revokes the user's *other* sessions and all their API tokens.

## Calling the API directly (CLI / scripts)

```sh
curl -H "Authorization: Bearer $TIDECOMB_TOKEN" http://host:8080/api/libraries
```

The token is compared in constant time and acts as a global admin.
`GET /api/session` reports who you are:
`{"ok":true,"username":"alex","admin":false,"roles":{"videos":"viewer"}}`.

## Admin API

All under `/api/users`, global-admin only (the SPA's Admin page uses
these):

| Route | Action |
|-------|--------|
| `GET /api/users` | list accounts (never includes password hashes) |
| `GET /api/sessions/all` | list signed-in devices |
| `DELETE /api/sessions/{id}` | sign one out |
| `POST /api/users` | create: `{username, password, admin, roles}` |
| `PATCH /api/users/{id}` | update `password` / `admin` / `roles` (each optional); password reset revokes the user's sessions |
| `DELETE /api/users/{id}` | delete account + its sessions |
| `POST /api/users/me/password` | self-service: `{current, new}` — any signed-in account |
| `POST /api/users/{id}/impersonate` | act as that user ("View as" in the UI) |
| `POST /api/impersonate/stop` | revert to the real identity |

Guards: usernames are lowercase `[a-z0-9._-]`, max 32; passwords follow
the password policy below; the last remaining admin cannot be demoted or
deleted; roles must reference configured libraries.

### Password policy

One setting, in Settings > Server (admin only), chooses how strict new
passwords must be:

| Policy | Minimum length | Meant for |
|---|---|---|
| `home` (default) | 8 characters | a server only on your own network |
| `standard` | 12 characters | a shared household, or access over a VPN |
| `exposed` | 14 characters | a server reachable from the Internet |

Every policy also refuses a password that is on a built-in list of
commonly used passwords, or that equals the account's username (ignoring
case), or that is longer than 72 bytes (the most the password hash can
use; a longer one is refused rather than silently shortened). There are
no rules about symbols or mixed case: length does more.

Changing the policy affects passwords set from then on: new accounts,
resets, password changes, and the `TIDECOMB_ADMIN_PASSWORD` seed. Existing
passwords keep working and nobody is signed out. Stricter policies also
make each stored password slower to crack should the database ever be
copied; an account's stored password is upgraded to that strength the
next time it signs in.

`--password-policy` / `TIDECOMB_PASSWORD_POLICY` sets the **weakest**
policy allowed. Settings can choose a stricter one, never a weaker one,
so a deployment file states the least the server will accept. With it
set, a `TIDECOMB_ADMIN_PASSWORD` that does not meet the policy stops the
server at startup with the reason, rather than creating a weaker admin.
When the server listens beyond `127.0.0.1` and the policy is `home`,
Settings > Server suggests a stricter one; it never blocks anything.

### Impersonation

A global admin can **impersonate** any other account to see the
dashboard exactly as that user does ("View as" on the Admin page). The
flag lives on the admin's *server-side session* (`impersonate` field),
so the cookie never changes and stopping is always possible; it is
honored only while the session's real identity is an admin. While
impersonating, the caller *is* the target for authorization purposes —
including losing admin rights, so the Admin page disappears until
"Stop" (`POST /api/impersonate/stop`). The topbar shows a "Viewing as"
banner. Bearer-token callers get a session created on the fly.

## What is NOT protected

- `GET /healthz` — always open, used by the container `HEALTHCHECK`.

## Security caveats (current state)

- **TLS is still a reverse-proxy concern**: credentials travel in
  cleartext over plain HTTP. Terminate TLS in front of the server for any
  remote access. The session cookie is marked `Secure` when the request
  came over HTTPS, which behind a proxy means listing it in
  `--trusted-proxies` (or forcing it with `--secure-cookies`); see
  [Behind a reverse proxy or tunnel](deploy-container.md#behind-a-reverse-proxy-or-tunnel).
- `/api/login` is **rate limited** in memory. One address gets 10 failed
  attempts per username per 15 minutes, and 30 across all usernames;
  IPv6 addresses count per /64. A household sharing one public address
  does not lock itself out when one person mistypes. Behind a reverse
  proxy, list the proxy in `--trusted-proxies`, or every visitor counts
  as the proxy and a few wrong passwords lock everyone out.
- Usernames are not secret: every signed-in user can list them (they feed
  the share pickers). Choose a password that would hold up even if the
  username is known. Signing in with an unknown username fails with the
  same message, after the same password-hashing work, as a wrong password,
  so the login form alone does not confirm which usernames exist.
- Every response carries `X-Content-Type-Options: nosniff`,
  `Referrer-Policy: same-origin` and `X-Frame-Options: DENY` (the dashboard
  cannot be framed by another site). The dashboard page also carries a
  `Content-Security-Policy` header limiting it to this server's own
  scripts, styles, images and connections, so a script injected into the
  page could not load code from, or send data to, anywhere else. The one
  exception is images from the
  [artwork lookup](artwork-lookup.md) catalogs' image hosts, so their
  covers can be shown. A reverse proxy does not need to add any of these,
  and should not replace them.
- The API token remains one shared secret; rotate it by changing
  `$TIDECOMB_TOKEN` and restarting. Sessions opened *with the token* survive
  rotation until they expire (30 days) or are signed out on
  **Settings › Users**.
