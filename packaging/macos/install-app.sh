#!/usr/bin/env bash
# Replaces the installed Tidecomb Server.app with a built one and relaunches it.
#
#   install-app.sh <built Tidecomb Server.app>
#
# Shared by `task macos:reinstall` and `task macos:install:signed`. Data is kept:
# the library config and index live outside the bundle, in
# ~/Library/Application Support/tidecomb.
set -euo pipefail

APP="${1:?usage: install-app.sh <built Tidecomb Server.app>}"
[ -d "$APP/Contents/MacOS" ] || { echo "install-app: $APP is not an app bundle" >&2; exit 1; }
DEST="/Applications/Tidecomb Server.app"

# Graceful quit first so the wrapper stops its tidecomb child and releases the
# DB; then force-clear any stragglers before overwriting the bundle. Quit by
# bundle id: the current one, and the pre-2026-11-24 one (an older install is
# still running under it until it is replaced).
osascript -e 'quit app id "com.tidecomb.mediaserver"' 2>/dev/null || true
osascript -e 'quit app id "com.tidecomb.server"' 2>/dev/null || true
pkill -x TidecombServer 2>/dev/null || true
pkill -f '/Applications/Tidecomb Server.app/Contents/MacOS/tidecomb-server' 2>/dev/null || true
# The server was "Tidecomb.app" before the rename, which is now the macOS
# client's name. Remove that path only when it is the old server (by bundle
# id), never the client.
old=/Applications/Tidecomb.app
if [ -d "$old" ] && [ "$(defaults read "$old/Contents/Info" CFBundleIdentifier 2>/dev/null)" = com.tidecomb.server ]; then
  pkill -f "$old/Contents/MacOS/" 2>/dev/null || true
  rm -rf "$old"
  echo "Removed the pre-rename server app ($old)."
fi
rm -rf "$DEST"
cp -R "$APP" "$DEST"
open "$DEST"
