# Contributing to Tidecomb Server

Thanks for considering a contribution.

## The easy path: open an issue

For a bug or an enhancement, a GitHub issue is the best way to contribute. Say what
you saw, what you expected, and (for a media problem) the container, codecs,
duration and size of the file. **Please don't paste real file names, paths or
library names**; the file's record id (`#/file/<id>` in the dashboard) plus its
library type is enough.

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

Subsystem conventions are in [CLAUDE.md](CLAUDE.md) and `.claude/rules/`; they apply
to people as much as to AI tools.

## Where this is going

Tidecomb is built mainly for personal use and a few friends. Not every enhancement
will be accepted, and there's no support commitment, so for anything larger than a
bug fix, open an issue to discuss it before writing code.

## License

The server is licensed under the [GNU AGPL v3](LICENSE). By signing the CLA you
agree your contribution is distributed under it, and that the maintainer may also
relicense it as described in the CLA.
