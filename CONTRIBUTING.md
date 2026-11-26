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
