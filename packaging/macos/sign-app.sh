#!/bin/sh
# sign-app.sh: sign Ether.app for distribution, nested binaries first.
#
# Usage: SIGN_IDENTITY="Developer ID Application: Name (TEAMID)" \
#          packaging/macos/sign-app.sh path/to/Ether.app
# Hardened runtime and a timestamp are required for notarisation.
set -eu

# shellcheck disable=SC1007
HERE=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
APP=${1:?usage: sign-app.sh path/to/Ether.app}
: "${SIGN_IDENTITY:?set SIGN_IDENTITY}"
RES="$APP/Contents/Resources"

sign() { codesign --force --options runtime --timestamp --sign "$SIGN_IDENTITY" "$@"; }

echo "==> codesigning ($SIGN_IDENTITY)"
# Only the server runs plugins. wazero compiles them to machine code in
# memory; without this entitlement the hardened runtime kills the server
# (SIGKILL) at the first plugin call. allow-jit alone is not enough.
sign --entitlements "$HERE/ether-server.entitlements" "$RES/ether"
for bin in "$RES/ffmpeg" "$RES/ffprobe" "$RES/dovi_tool" "$APP/Contents/MacOS/ether-tray"; do
  sign "$bin"
done
sign "$APP"
codesign --verify --deep --strict "$APP"
codesign -d --entitlements - --xml "$RES/ether" 2>/dev/null |
  grep -q allow-unsigned-executable-memory ||
  { echo "sign-app: the server lost its plugin entitlement" >&2; exit 1; }
