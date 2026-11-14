# macOS deployment (`Tidecomb Server.app`)

On macOS the server ships as a **menu-bar app in a DMG**, not as a container
and not as a bare CLI binary. `Tidecomb Server.app` supervises the same
`tidecomb serve` process everything else runs, and bundles its own copies of
ffmpeg, exiftool, kid3-cli and the libheif tools — so there is **no Homebrew
dependency on the machine that installs it**.

- How the bundle is assembled, and the tool-specific traps in doing so:
  [`packaging/macos/README.md`](../../packaging/macos/README.md).

## Running it

Open the DMG and drag `Tidecomb Server.app` to `/Applications`. On launch it
places a photo-stack icon in the menu bar with **Open Dashboard**, **Share on
Local Network**, **Advanced Settings…** and **Quit**; there is no Dock icon or
window (it is an `LSUIElement` agent app).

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
task macos:deps     # once: Homebrew tools
task macos:dmg      # frontend -> app bundle -> ad-hoc signed DMG -> verify
```

Output lands in `dist/macos/`. `macos:dmg` runs `macos:verify` at the end;
run it alone against any bundle with `task macos:verify APP=path/to.app`.

Useful overrides: `ARCH=amd64` for Intel, `VERSION=x.y.z` to set the bundle
version (untagged builds fall back to `0.0.0`, since Apple requires
period-separated integers), and `DEVELOPER_ID=...` for a distribution build.

### Verify before you trust it

The failure this guards against is a bundle that works perfectly on the build
machine because Homebrew is installed, and breaks on every other Mac. **A
valid code signature does not imply a working bundle** — the first build on
2026-08-06 signed cleanly while libheif could not load libde265 at all, so
HEIC thumbnails were dead and nothing else showed a symptom.

`task macos:verify` checks the things that actually fail: no Mach-O in the
bundle references `/opt/homebrew`, no library carries a duplicate `LC_RPATH`
(dyld rejects those outright), every helper runs with Homebrew stripped from
`PATH`, the signature validates, and the version strings are shaped the way
notarization requires.

## Distribution

DMGs are published to GitHub Releases with `task release:macos`. The release
also carries the corresponding-source asset that the bundled GPL/LGPL tools
oblige us to attach, and testers have to get past Gatekeeper (below).

Builds are **ad-hoc signed** until there is a $99 Apple Developer account:
they run on the machine that built them, because a locally built app carries no
quarantine attribute, but Gatekeeper blocks them on every other Mac. `spctl -a`
reporting `rejected` is expected, and released builds are marked prerelease for
that reason. Testers can get past it (System Settings → Privacy & Security →
Open Anyway, or `xattr -dr com.apple.quarantine`), which is fine for a handful
of people who know you and wrong as a general distribution story.

Developer ID signing and notarization are not set up yet.

**License texts are handled.** `build-dmg.sh` collects them from the packages
actually bundled — ffmpeg, libheif, libde265, x264/x265, and exiftool's
upstream README — and the two that ship no usable license file — the kid3
cask, and exiftool's Artistic option — are committed under
`packaging/macos/licenses/`. `Resources/licenses/README.txt` indexes what
covers what.

### ffmpeg and libheif bundle stock Homebrew binaries

Through 2026-08-20 the app built its own LGPL-only ffmpeg and a decode-only
libheif, with every GPL-capable encoder disabled, to avoid the GPL-3.0
Homebrew's `--enable-gpl` build and libheif's x265 encoder link would
otherwise carry. That's dropped now: `kid3-cli` was already bundled and is
GPL-2.0+/3.0, so the from-source build never kept the *DMG* GPL-free, only
these two components' own classification — at the cost of real maintenance
(a 40s+25s build step, hand-pinned checksums, the auto-detection traps below
if this is ever revisited). It also blocked H.265 re-encoding of phone video
to shrink library size, a planned feature that needs `libx265` — which the
old build deliberately excluded (the Docker image's Ubuntu `ffmpeg` package
already has it; this brings the Mac build in line rather than leaving it
unable to do what the container can).

`tidecomb` still only ever *exec's* these tools, never links them, so nothing about
the server's own licensing changed. What changed is the source-availability
duty the DMG carries for these two components — same shape as it already
carried for kid3/libde265/Qt (below).

For the record, the two traps the from-source build existed partly to avoid
re-discovering: `-DWITH_X265=OFF` alone didn't stop libheif's CMake from
auto-detecting x264 (present as an ffmpeg dependency) and pulling in a GPL
decoder plugin, and `-DENABLE_PLUGIN_LOADING=OFF` was needed because
plugin-loaded decoders resolve a build-time-compiled path that can't work
inside a relocatable `.app`. Neither applies to a stock install.

### Corresponding source

Distributing the GPL/LGPL helpers obliges us to make their source available.
Of the routes the licenses allow, this project takes the simplest — GPLv2
§3(a) / GPLv3 §6(a), *accompany the binary with the source*:

```sh
task macos:sources     # assembles dist/macos/sources/ (a few KB, not a copy of source)
```

Publish that directory's contents as assets on the **same release** as the
DMG. The obligation is then discharged at release time. The alternative, a
written offer (§3(b)/§6(b)), was deliberately **not** chosen: it is a binding
commitment by a named entity to supply source to any third party who asks, for
three years, and it buys nothing here beyond a smaller upload.

Every bundled copyleft component — ffmpeg, libx264, libx265, libheif,
libde265, kid3-cli/libkid3-core, Qt — is an **unmodified** upstream release
built by Homebrew or by the kid3 project's own cask; none of it is patched or
reconfigured by this project (that stopped being true only for ffmpeg/libheif
under the old from-source build, and even then no patches were applied). So
`task macos:sources` doesn't re-download and re-host tarballs we'd just be
forwarding unchanged — it collects each component's Homebrew formula/cask
(`brew cat`), which already names the exact upstream source URL, checksum,
and any patches Homebrew applies, plus a quick-reference manifest. That
recipe file **is** "the scripts used to control compilation" the license
asks for; the URL it names is already a stable, public, checksummed place to
get the source. Re-hosting a copy would only add archive size (this used to
run ~64 MB; the manifest is a few KB) without adding any assurance the recipe
doesn't already provide.

exiftool needs nothing extra — it is a Perl script, already shipped in readable
source form at `Contents/Resources/exiftool`.

Re-run `task macos:sources` on the machine that built the DMG — it reads
installed-package versions directly (`brew list --versions`, plus the bundled
kid3.app's Qt framework for the one component with no standalone Homebrew
formula here), so it can't silently drift from what actually shipped.

The exact tool versions bundled **in a running server**, each linked to its
upstream source, are also listed on that server's Settings > Server page —
better transparency for someone auditing a live instance than a release-page
asset they'd have to go find.
