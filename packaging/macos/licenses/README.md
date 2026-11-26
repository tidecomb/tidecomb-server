# Bundled-tool license texts

`build-dmg.sh` copies every `*.txt` in this directory into
`Tidecomb Server.app/Contents/Resources/licenses/`. Shipping these is a
**distribution requirement** for the GPL/LGPL media tools bundled in the app
(see `TC-0003` → Licensing).

Most of this is now automatic — `build-dmg.sh` collects each tool's license
straight out of the Homebrew package actually bundled (ffmpeg and libheif are
stock Homebrew builds as of 2026-08-21, not built from source by this
project — see `../README.md`), so the texts track the versions shipped. The
three struck through below are committed here instead, because their
upstreams ship no usable license file (kid3 cask, exiftool's README) or
because the tool itself is not sourced from Homebrew at all: `czkawka_cli` is
downloaded prebuilt from upstream's GitHub release (see `../build-dmg.sh`,
2026-09-03 — Homebrew's `czkawka` formula pulls in a full GTK4 stack that only
its GUI needs), so there is no local Cellar copy to collect a license text
from; `czkawka-LICENSE.txt` is upstream's MIT text, copied in manually and
worth re-checking against upstream on a version bump.

| File | Covers | License |
|------|--------|---------|
| ~~`ffmpeg-GPLv3-LICENSE.txt`~~ | ffmpeg, ffprobe | **handled automatically** — copied from the installed Homebrew package's `COPYING.GPLv3`/`LICENSE.md`. **GPL-3.0** (stock build, includes libx264/libx265) |
| ~~`x264-LICENSE.txt`~~ / ~~`x265-LICENSE.txt`~~ | libx264, libx265 (linked by ffmpeg) | **handled automatically** — copied from the installed Homebrew packages. GPL-2.0+ |
| **`exiftool-Artistic-LICENSE.txt`** (committed) | exiftool | GPL-1.0+ / Artistic (dual — the Artistic option is not copyleft) |
| **`kid3-LICENSE.txt`** (committed) | kid3-cli (+ TagLib) | GPL-2.0+/3.0 (TagLib LGPL) |
| ~~`libheif-LICENSE.txt`~~ | libheif, heif-convert, heif-thumbnailer | **handled automatically** — copied from the installed Homebrew package's `COPYING`. **LGPL-3, plus GPL x265** (stock build; libheif itself is LGPL-3 but links libx265 for HEIC encoding this app never performs) |
| ~~`libde265-LICENSE.txt`~~ | libde265 (HEVC decode) | **handled automatically** — copied from the installed package by `build-dmg.sh`. **LGPL** — its `COPYING` covers the library under the LGPL and only the sample apps under MIT (this table previously said GPL-3.0, which was wrong) |
| **`czkawka-LICENSE.txt`** (committed) | czkawka_cli (perceptual similar-media detection) | **MIT** — upstream's `LICENSE_MIT_EVERYTHING_OUTSIDE_ANY_CARGO_APP_LIBRARY`; its GPL-3.0 GUI siblings Krokiet/Cedinia are not bundled |

The corresponding source for all of the above is assembled by
`task macos:sources` (see `../collect-sources.sh`) — a link manifest, not a
re-hosted copy, since every one of these is an unmodified upstream release
Homebrew or the kid3 project built. The exact versions bundled in a running
server, each linked to its source, are also on that server's Settings >
Server page.

`build-dmg.sh` writes a `README.txt` index into `Resources/licenses/` listing
which text covers which tool, and `verify-bundle.sh` fails the build if any
expected license is missing — so a bundled tool cannot ship without its
license.
