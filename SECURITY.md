# Security

## Reporting a vulnerability

**Please don't open a public issue for a security problem.** Report it privately,
either way:

- GitHub: the repository's **Security** tab, then **Report a vulnerability**.
- Email: <support@tidecomb.com>, with "security" in the subject.

Include the server version (Settings in the dashboard, or `GET /api/version`), how
you run it (macOS app, container or built from source), and the steps to
reproduce. If it can be reproduced with the latest code, say so. **Don't send real
file names, paths, library names, media, passwords or tokens.**

## Running the server safely

- The server has no built-in TLS. To reach it from the internet, put it behind a
  reverse proxy or tunnel and follow
  [TLS / exposure](docs/user/deploy-container.md#tls--exposure).
- Choose strong passwords; see the
  [password policy](docs/user/authentication.md#password-policy).
- The server runs external tools (such as ffmpeg and exiftool) on your media. Keep
  the server and those tools up to date, and be careful with files from sources you
  don't trust.
