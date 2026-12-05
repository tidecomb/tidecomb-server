# macOS deployment (`Tidecomb Server.app`)

On macOS the server ships as a **menu-bar app in a DMG**, not as a container
and not as a bare CLI binary. `Tidecomb Server.app` supervises the same
`tidecomb serve` process everything else runs, and bundles its own copies of
ffmpeg, exiftool, kid3-cli and the libheif tools — so there is **no Homebrew
dependency on the machine that installs it**.

It needs an Apple Silicon Mac with **macOS 26 or later**.

- How the bundle is assembled, and the tool-specific traps in doing so:
  [`packaging/macos/README.md`](../../packaging/macos/README.md).

## Running it

Open the DMG and drag `Tidecomb Server.app` to `/Applications`. On launch it
places a photo-stack icon in the menu bar with **Open Dashboard**, **Share on
Local Network**, **Start at Login**, **Advanced Settings…** and **Quit**; there
is no Dock icon or window (it is an `LSUIElement` agent app).

**On first launch it asks you to create an administrator account.** This is not
optional: the server refuses to listen on anything but loopback without
credentials, so an account is what makes the app reachable from your phone or
tablet at all. The password is handed to the server once to seed the account and
is never stored by the wrapper — manage users afterwards from the dashboard's
Admin page.

The dashboard is at **<http://127.0.0.1:8080>**. The wrapper prepends the
bundled `Contents/Helpers` to `PATH` before starting the server, so the
server's existing `exec.LookPath("ffmpeg")` calls resolve to the vendored
tools rather than to anything the user happens to have installed.

Quitting from the menu terminates the server; the app also exits if the
server stops on its own — showing the server's error output rather than
vanishing silently, since the usual cause is a refused bind.

### Sharing on the local network

**Share on Local Network** is on by default: it binds the server to all
interfaces and advertises it over Bonjour as `_tidecomb._tcp`, so the Android and
Apple apps find it without anyone typing an IP address.

macOS asks for **local network** permission the first time — the prompt covers
both the advertisement and incoming connections, and discovery does not work if
it is declined. Grant it under System Settings > Privacy & Security > Local
Network. Depending on your firewall settings you may also be asked to allow
incoming connections.

Switch the menu item off when you are on a network you do not trust — a café or
hotel Wi-Fi. That withdraws the advertisement and rebinds the server to
loopback, so only this Mac can reach it. The server restarts either way, which
briefly interrupts anything streaming.

Note the app publishes through Apple's Bonjour rather than the server's own
responder, and therefore always starts `tidecomb serve` with `--announce=false`.

### Starting automatically

On first launch, once the server is up, the app asks once whether to **start
when you log in**. Your answer can be changed any time with the **Start at
Login** menu item, or under System Settings > General > Login Items, where the
app appears by name. It is never turned on without asking.

This starts the server at **login, not at boot**: after a restart nothing runs
until someone logs in to this Mac. On a Mac that runs without a screen or
keyboard (a Mac mini in a closet), also turn on automatic login under System
Settings > Users & Groups. macOS does not offer automatic login while FileVault
is on, so such a machine waits at the login screen after every restart.

Without the login item, the app may still come back after a restart, but only
because macOS reopens the apps that were running when you shut down ("Reopen
windows when logging back in"). That does not happen after a power cut or a
crash, so do not rely on it for a server.

### Advanced settings

The server reads a number of `TIDECOMB_*` environment variables (the
[container docs](deploy-container.md) and [metrics](metrics.md) name them), and
an app launched from the Dock has no way to be given any. **Advanced
Settings…** is that way: a plain text editor over one file,

```
~/Library/Application Support/tidecomb/server.env
```

beside `index.db`. One setting per line, `NAME=value`; a line starting with `#`
is a comment. A new file starts with a commented-out cheat sheet. For example, to
let Prometheus scrape this Mac (see [metrics](metrics.md#turning-on-metrics)):

```
TIDECOMB_METRICS_TOKEN=a-long-random-string
```

The editor checks the text as you type and will not let you save a file that is
malformed:

- every line is `NAME=value` (spaces around `=` are ignored; one pair of quotes
  around the value is removed; a `#` inside a value is part of the value, so
  there are no trailing comments);
- names start with `TIDECOMB_`, so the file cannot change `PATH` or anything else
  the app depends on;
- a name may appear once;
- `TIDECOMB_ADMIN_USER` and `TIDECOMB_ADMIN_PASSWORD` are refused: they only
  create the first account and a password does not belong in a file;
- a name this version of the server does not read is a warning, not an error.

**Save and Restart Server** restarts the server (anything streaming is briefly
interrupted). The editor cannot know whether the server accepts a *value* — a
malformed address in `TIDECOMB_TRUSTED_PROXIES`, say — so if the server does not
come up, the app puts the previous file back, starts the server again, and shows
the server's own error message. A mistake costs a few seconds, not a server that
will not start.

The file is created with mode 600 because it can hold a token. Values set here
win over the same variable in the app's own environment. It is read each time the
server starts; if you edit it with another editor, quit and reopen the app. A line with a syntax error in a hand-edited file is skipped and
logged, rather than stopping the server.

### Where its data lives

Same defaults as every other platform — the app introduces no macOS-specific
paths:

| What | Path | Override |
|------|------|----------|
| SQLite database | `index.db` in the XDG config dir | `--db-path` / `$TIDECOMB_DB_PATH` |
| Thumbnail/preview cache | the data dir | `--data-dir` / `$TIDECOMB_DATA_DIR` |

Libraries are **not** configured here — they live in the database and are
managed from the dashboard's Settings > Libraries page or `tidecomb library`. See
[usage.md](usage.md).

Note that macOS asks for permission the first time the server reads
Photos, Desktop, Documents or an external volume. If a scan finds nothing in
a directory that plainly contains media, check
System Settings > Privacy & Security > Files and Folders.

## Building the DMG

```sh
task macos:deps     # once: Go, Node.js and Python 3.12 or newer
task macos:dmg      # frontend -> app bundle -> ad-hoc signed DMG -> verify
```

You also need Xcode, for the menu-bar app. The media tools that go into the app
are **not** taken from your Mac: the build downloads the versions listed in
[`packaging/macos/pins.json`](../../packaging/macos/pins.json), checks each
against its SHA-256 and keeps them in `.cache/`. Installing or upgrading
Homebrew packages does not change what is bundled.

Output lands in `dist/macos/`. `macos:dmg` runs `macos:verify` at the end.
`VERSION=x.y.z` sets the bundle version (other builds fall back to `0.0.0`,
since Apple requires period-separated integers).

### Verify before you trust it

The failure this guards against is a bundle that works on the build machine and
breaks on every other Mac. **A valid code signature does not imply a working
bundle** — the first build on 2026-08-06 signed cleanly while libheif could not
load libde265 at all, so HEIC thumbnails were dead and nothing else showed a
symptom.

`task macos:verify` runs two checks:

- the tools run with nothing else on `PATH`, kid3 writes and reads back a tag,
  and the signature and version strings are valid;
- everything in the app comes from a pinned download or from Tidecomb, nothing
  needs a newer macOS than 26 or loads a library from outside the app, no DVD or
  Blu-ray library is named in it, and every license text and source entry is
  there.

## Distribution

Each [GitHub release](https://github.com/tidecomb/tidecomb-server/releases/latest)
carries the DMG, signed with a Developer ID certificate and notarized by Apple,
so it opens with the ordinary "downloaded from the Internet" prompt and needs no
change to Gatekeeper. An app you build yourself is ad-hoc signed: it runs on the
Mac that built it, and Gatekeeper blocks it on other Macs.

A published build is made in two steps, neither of which can do the other's job:
`task release:macos:build` builds, checks, signs and (when asked) notarizes, and
publishes nothing; `task release:macos:publish` uploads that same file to a
draft GitHub release. See
[`packaging/macos/README.md`](../../packaging/macos/README.md).

## Licenses and source

The app carries third-party software under the GPL, the LGPL, the MPL and
permissive licenses. Inside it, under
`Contents/Resources/licenses/`:

- `README.txt` lists every bundled component, its version and license;
- a folder per component holds its license texts, and the `third-party-*` files
  hold the notices for Rust crates, Go modules and web packages;
- `SOURCES.txt` says where to get the source of each GPL, LGPL and MPL part,
  with the SHA-256 of each download or the Git commit.

The source links are the upstream projects' own downloads; Tidecomb does not
host a copy. A release also attaches an archive with that list, the Homebrew
build recipes and Tidecomb's packaging scripts. The bundled programs are not
patched; to run from inside the app, their library references are rewritten,
one path compiled into libggml is replaced, and they are signed again.

ExifTool is a Perl script and is in the app as source, at
`Contents/Resources/exiftool`.

The LGPL libraries are separate files in `Contents/Helpers`. If you replace one,
sign the app again with your own identity, or it will not start.

FFmpeg and libheif are Homebrew's builds. FFmpeg's includes the x264 and x265
encoders (the server uses x265 to re-encode video to HEVC), so it is under the
GPL version 3.

The tool versions in a running server, each with a link to its project, are also
listed on its Settings > Server page.
