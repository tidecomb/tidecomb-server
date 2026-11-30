# Container deployment

A single self-contained container is provided and verified (scan,
search, streaming, and HEIC thumbnails all working in-container). The
database is an embedded SQLite file on the `/data` volume — there is no
separate database service to run. Because records store only library ids
and *relative* paths, the same database works whether libraries are
mounted at `/run/media/...` on a workstation or `/media/...` in a
container — only the `path:` values in the mounted config differ.

The image builds the frontend (node) and a static `tidecomb` binary (go), then
runs on an Ubuntu 26.04 base (its libheif is new enough for recent iPhone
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
(e.g. `/media/videos`). The image presets `TIDECOMB_DB_PATH` to
`/data/index.db`. Repo-local instance state (the local DB) lives under
the gitignored/dockerignored `.data/` tree.

## Run the published image

From version 0.1.5, the image is built for 64-bit Intel and AMD (`amd64`) and 64-bit ARM (`arm64`); Docker pulls the
one that matches your computer. Save this as
`docker-compose.yml` in an empty folder, then change the password and the media
paths:

```yaml
services:
  tidecomb:
    image: ghcr.io/tidecomb/tidecomb-server:latest
    restart: unless-stopped
    ports:
      - "127.0.0.1:8080:8080"   # this computer only; see below
    environment:
      # Creates the first administrator when there are no users yet.
      TIDECOMB_ADMIN_USER: admin
      TIDECOMB_ADMIN_PASSWORD: "replace-with-your-own-password"
    volumes:
      - tidecomb-data:/data
      - /path/to/media/videos:/media/videos:ro
      - /path/to/media/photos:/media/photos:ro
      - /path/to/media/music:/media/music:ro

volumes:
  tidecomb-data:
```

```sh
docker compose up -d
```

Open <http://127.0.0.1:8080>, sign in, and add each library on Settings >
Libraries using its path inside the container, such as `/media/videos`.

To reach the server from phones and tablets on a network you trust, change the
port line to `"8080:8080"` and enter this computer's address in the app. That
connection is plain HTTP; read [TLS / exposure](#tls--exposure) before using it
from anywhere else.

The published image runs as user and group 10001, which must be able to read
your media. To edit metadata, build the image yourself with your media owner's
`PUID` and `PGID` (below).

## What the image's FFmpeg can and cannot do

The image includes no DVD or Blu-ray libraries. The build checks for them and fails if it finds one.

From version 0.1.5, the image builds FFmpeg itself. It reads the formats and codecs FFmpeg supports on its own, plus
AV1, and encodes H.264 and H.265. Compared with the FFmpeg in earlier images:

- **Japanese ARIB captions and European DVB teletext** in `.ts` recordings cannot be decoded. Expect converting or
  encoding a file that carries them to fail.
- **AVS3 and JPEG XL** cannot be decoded.
- **No hardware acceleration.** Tidecomb never used it for video. It matters only if you run `ffmpeg` inside the
  container yourself, which also has fewer extra encoders and filters and no HTTPS.

## Source and licenses

The image holds other people's software, much of it under licenses such as the GNU GPL. From version 0.1.5, the source
for a published image is a second image in the same place, tagged with the version followed by `-source`. It covers
Ubuntu's packages at their exact versions, FFmpeg, libvmaf, kid3, czkawka and its Rust crates, and Tidecomb itself.
It is more than 1 GB, holds only files, and you don't need it to run the server. To copy the files out, replacing
`VERSION` with the version you run (such as `0.1.5`):

```sh
docker pull --platform linux/amd64 ghcr.io/tidecomb/tidecomb-server:VERSION-source
docker create --platform linux/amd64 --name tidecomb-source ghcr.io/tidecomb/tidecomb-server:VERSION-source none
docker cp tidecomb-source:/sources ./tidecomb-sources
docker rm tidecomb-source
```

The `--platform` option is needed on other kinds of computer too: the one source image covers every architecture.

The licenses are inside the server image. Start with this file, which says where each one is:

```sh
docker run --rm --entrypoint cat ghcr.io/tidecomb/tidecomb-server /usr/share/doc/tidecomb/SOURCE.txt
```

An image you build yourself has the licenses but no source image. `task image:sources` in the repository collects the
same files.

## Source for FFmpeg and libvmaf

From version 0.1.5, the image includes FFmpeg (as built here, GNU GPL version 3 or later) and libvmaf
(BSD-2-Clause-Patent), built from their unmodified sources:
[ffmpeg-8.1.3.tar.xz](https://ffmpeg.org/releases/ffmpeg-8.1.3.tar.xz) and
[libvmaf 3.2.1](https://github.com/Netflix/vmaf/archive/refs/tags/v3.2.1.tar.gz). Each image records the versions,
checksums, licenses and build settings of its own copy:

```sh
docker run --rm --entrypoint cat ghcr.io/tidecomb/tidecomb-server /opt/ffmpeg/share/doc/ffmpeg-source/SOURCE.txt
```

## Source for kid3

The image includes `kid3-cli` (GNU GPL version 2 or later), built from kid3's unmodified source. Download the source
of the version in the current image from KDE:
[kid3-3.10.2.tar.xz](https://download.kde.org/stable/kid3/3.10.2/kid3-3.10.2.tar.xz), or from
[KDE's archive](https://download.kde.org/Attic/kid3/3.10.2/) once it moves there. Each image records the exact
version, checksum, license and build steps for its own copy in `/opt/kid3/share/doc/kid3-source/`:

```sh
docker run --rm --entrypoint cat ghcr.io/tidecomb/tidecomb-server /opt/kid3/share/doc/kid3-source/SOURCE.txt
```

## Build from source

Get the code first. The commands and `docker-compose.example.yml` in the rest of
this page are for this copy:

```sh
git clone https://github.com/tidecomb/tidecomb-server.git
cd tidecomb-server
cp docker-compose.example.yml docker-compose.yml   # then edit it
```

In your copy, change the example token and password, edit the media paths, and
create the data folder as the comment beside the `/data` volume describes.

```sh
docker compose up -d --build
# define libraries once (or use the dashboard Settings > Libraries page):
docker compose exec tidecomb tidecomb library add --id videos --name Videos --path /media/videos --type video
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

When adding a library, use the path **inside the container** (such as
`/media/videos`). The dashboard's **Browse…** button sees only the container's
filesystem, so a drive appears there once it is mounted as a volume.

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

### Behind a reverse proxy or tunnel

A proxy hides the real client: every request reaches the server from the
proxy's address, over plain HTTP. Two settings tell the server what the
proxy knows:

| Setting | Effect |
|---------|--------|
| `--trusted-proxies` / `TIDECOMB_TRUSTED_PROXIES` | Comma-separated CIDRs or single addresses of your proxies. Requests **from** these addresses may name the real client in `X-Forwarded-For` and the original scheme in `X-Forwarded-Proto`. Empty (the default): those headers are ignored and the connecting address is the client. |
| `--secure-cookies` / `TIDECOMB_SECURE_COOKIES` | Always mark the session cookie `Secure`. Only for a server that every client reaches over HTTPS; a browser on plain `http://` drops a `Secure` cookie and cannot sign in. Not needed when a trusted proxy sends `X-Forwarded-Proto`. |
| `--password-policy` / `TIDECOMB_PASSWORD_POLICY` | The weakest password policy allowed: `home` (default, 8 characters), `standard` (12) or `exposed` (14). For a server reachable from the Internet, set `exposed`. Settings > Server can only choose something stricter. See [Password policy](authentication.md#password-policy). |

With the proxy trusted, the login rate limit counts each visitor on their
own (without it, ten wrong passwords from anyone lock everyone out for 15
minutes), and the session cookie is marked `Secure` for visitors who
arrived over HTTPS. Plain-HTTP access on the LAN is unchanged.

How the client is found: the server reads `X-Forwarded-For` from the right,
skips addresses that are themselves trusted proxies, and takes the first one
that is not. Proxies append the address they received the request from, so
anything a visitor writes into the header themselves sits further left and
is never read.

**Trust as little as possible.** List the proxy's own address, not a whole
network, when other things share that network. In particular, if the
container also publishes a port, LAN connections arrive from the Docker
network's gateway address; trusting the whole subnet would trust them too,
and any LAN device could then claim to be any client.

#### Example: Cloudflare Tunnel

`cloudflared` runs beside the server on a private network with a fixed
address, and only that address is trusted. The server publishes no port:

```yaml
services:
  tidecomb:
    # ... image, volumes and environment as above ...
    environment:
      TIDECOMB_TRUSTED_PROXIES: 172.30.0.2
    networks: [tunnel]
    # no `ports:` — the only way in is through the tunnel

  cloudflared:
    image: cloudflare/cloudflared:${CLOUDFLARED_VERSION}   # pin a release
    command: tunnel --no-autoupdate run
    environment:
      TUNNEL_TOKEN: ${CLOUDFLARE_TUNNEL_TOKEN}
    networks:
      tunnel:
        ipv4_address: 172.30.0.2

networks:
  tunnel:
    ipam:
      config:
        - subnet: 172.30.0.0/24
```

In the Cloudflare dashboard, point the tunnel's public hostname at
`http://tidecomb:8080`. Cloudflare adds the visitor's address to
`X-Forwarded-For` and sets `X-Forwarded-Proto: https`, so no
`--secure-cookies` is needed. Consider rate-limiting `/api/login` at
Cloudflare as well.

For Caddy, nginx or Traefik on the same host, the same applies: trust the
proxy container's fixed address (or `127.0.0.1` if the proxy runs on the
host and the server listens on loopback). Caddy and Traefik send
`X-Forwarded-Proto` by default; nginx needs
`proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;` and
`proxy_set_header X-Forwarded-Proto $scheme;`.
