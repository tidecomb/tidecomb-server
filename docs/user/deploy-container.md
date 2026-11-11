# Container deployment

A single self-contained container is provided and verified (scan,
search, streaming, and HEIC thumbnails all working in-container). The
database is an embedded SQLite file on the `/data` volume — there is no
separate database service to run. Because records store only library ids
and *relative* paths, the same database works whether libraries are
mounted at `/run/media/...` on a workstation or `/media/...` in a
container — only the `path:` values in the mounted config differ.

The image builds the frontend (node) and a static `tidecomb` binary (go), then
runs on an Ubuntu 24.04 base (its libheif is new enough for recent iPhone
HEICs; the libde265 plugin supplies the HEVC decoder).

The `docker-compose.yml` file is **machine-local and gitignored** — only
the `docker-compose.example.yml` template is committed. Copy the example
to the real file and edit its host media mount paths (or just run `task
up`, which generates the file from the example on first run via the
`compose` Task).

Libraries are **defined in the database** (on the `/data` volume), not a
config file. After the stack is up, add each library on the dashboard's
Settings > Libraries page or with `tidecomb library add` (below) — the
in-container `path` you give must match the library's mount target
(e.g. `/media/clips`). The image presets `TIDECOMB_DB_PATH` to
`/data/index.db`. Repo-local instance state (the local DB) lives under
the gitignored/dockerignored `.data/` tree.

## Running

```sh
docker compose up -d --build
# define libraries once (or use the dashboard Settings > Libraries page):
docker compose exec tidecomb tidecomb library add --id clips --name Clips --path /media/clips --type video
docker compose exec tidecomb tidecomb scan   # initial + subsequent scans (or the dashboard Scan button)
```

## Volumes and environment

| Mount | Purpose |
|-------|---------|
| `/data` | SQLite database (`index.db`: index + library/user config) + thumbnail cache |
| `/media/<lib>` | one volume per library (read-only by default; `:rw` to allow metadata editing) |

The SQLite database lives on the writable `/data` volume, so it persists
across image rebuilds. It now holds both the derived files index **and**
your library/user definitions, so back it up by copying `index.db` (and
its `-wal`/`-shm` sidecars, or after a clean stop). Deleting it discards
the library and user config too, not just the rebuildable index.

Media volumes are mounted **read-only by default**. To edit metadata from
the dashboard (write tags back into files), mount a library `:rw` **and**
run the app as a user that owns the host media: set the `PUID`/`PGID`
build args (`docker-compose.example.yml`) to your media owner's uid/gid.
Editing is disabled (Edit button greyed out) whenever the server cannot
write the library — a read-only mount or a uid mismatch..

Environment: `TIDECOMB_TOKEN` (dashboard auth — required off loopback).
`TIDECOMB_DATA_DIR` and `TIDECOMB_DB_PATH` are preset in the
image.

## TLS / exposure

The app speaks plain HTTP and authenticates every `/api` route with the
bearer token (the login page stores it as an HttpOnly cookie). For remote
access, terminate TLS at a reverse proxy (Caddy is the least-config
option; Traefik or nginx also fine) in front of the container, and
publish only the proxy. The compose file binds the app to `127.0.0.1` by
default — do not expose port 8080 directly to untrusted networks.
