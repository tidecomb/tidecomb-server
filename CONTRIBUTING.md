# Contributing to Tidecomb Server

Thanks for considering a contribution.

## The easy path: open an issue

For a bug or an enhancement, a GitHub issue is the best way to contribute. Say what
you saw, what you expected, and (for a media problem) the container, codecs,
duration and size of the file. **Please don't paste real file names, paths or
library names**; the file's record id (`#/file/<id>` in the dashboard) plus its
library type is enough.

## Building from source

You need Go (the version in `go.mod`), Node.js with npm (the container image builds
with Node 22) and [Task](https://taskfile.dev). The server runs these media tools as
separate programs, so install them too.

Ubuntu:

```sh
sudo apt install ffmpeg libimage-exiftool-perl kid3-cli \
  libheif-examples libheif-plugin-libde265 heif-thumbnailer
```

macOS (`kid3` is a cask; `brew install kid3` fails):

```sh
brew install ffmpeg exiftool libheif
brew install --cask kid3
```

Optional, each only for its own feature: `czkawka_cli` (similar-media detection),
`whisper-cli` from whisper.cpp (speech-to-text subtitles), and on Linux `vips`
(`libvips-tools`) and `dcraw_emu` (`libraw-bin`) for photo and RAW conversion. macOS
uses its built-in `sips` for conversion.

```sh
task build       # dashboard and binary
task libs:seed   # fill the local test libraries with synthesized media
task run         # serve them on http://127.0.0.1:8081
task test        # go vet and the test suite
```

The server is built, tested and shipped with our own FFmpeg build, and another version
can behave differently. Your system's is fine to start with: `task test` prints a warning
when the one it finds is not ours, and Ubuntu's fails `TestToolchain`, because it has no
libvmaf for the encode quality check. On Linux, `task ffmpeg:install` builds ours (it needs
Docker) and installs it in `/opt/ffmpeg`, linked from `/usr/local/bin`. It is built on
Ubuntu 26.04 and uses that release's libraries. Its version and features are in
`packaging/ffmpeg/ffmpeg.conf`.

A test that needs a missing tool skips itself, so install the tools before trusting
a passing run.

The container image ships other versions of those tools, so there is a second run
inside it (it needs Docker, and takes a while the first time, which builds FFmpeg):

```sh
task image:test          # the suite in the image, for this machine's architecture
task image:test:remote   # the same on another machine, for the other one
task smoke:web:image     # the browser checks, served from the image
task up:tested           # image:test, then `task up` only if it passes
```

They test the committed `HEAD`, not uncommitted changes. `image:test` ends with the list of
skipped tests: read it, since a skip still passes. The remote run takes its Docker
host from `IMAGE_TEST_DOCKER_HOST` (such as `ssh://user@host`), in the environment
or in a `.env` file at the top of the repository, which git ignores.

## Pull requests

A pull request is welcome, especially one that fixes a bug you reported and have
tested. Before it can be merged:

1. **Sign the CLA once.** A bot comments on your first PR with instructions; reply
   with the sentence it asks for. The agreement is in [CLA.md](CLA.md). In short,
   you keep your copyright and grant the project the right to use and relicense
   your contribution. Nothing is merged without it.
2. **Keep it small and focused.** One fix or one enhancement per PR.
3. **Run the checks.** `task test` (go vet plus the full suite) must pass, and
   `gofmt -l $(git ls-files '*.go')` must report nothing. For frontend changes,
   `cd web && npm run build`.
4. **Add a test** that fails without your change, where practical. Tests must
   synthesize their media; never depend on anyone's real library.
5. **If you change the HTTP API**, update `docs/developer/openapi.yaml` in the same
   PR. The native clients are built against it.

Code comments and commit messages cite ids such as `TC-0123`. They point to the
maintainer's private design tracker, which isn't published. You don't need it to
contribute: if a comment doesn't make sense without it, say so in an issue.

## Before larger work

Not every enhancement will be accepted, so for anything larger than a bug fix, open
an issue to discuss it before writing code.

**Security problems don't go in a public issue**; see [SECURITY.md](SECURITY.md).

## License

The server is licensed under the [GNU AGPL v3](LICENSE). By signing the CLA you
agree your contribution is distributed under it, and that the maintainer may also
relicense it as described in the CLA.
