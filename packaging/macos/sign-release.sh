#!/bin/sh
# sign-release.sh: turn CI's ad-hoc DMG into the signed, notarised one.
#
# The app is CI's own build; only signatures and the notarisation tickets
# change. Upload the result over the draft's DMG. The release workflow then
# checks it against CI's build before publishing.
#
# Usage: SIGN_IDENTITY="Developer ID Application: Name (TEAMID)" \
#        NOTARY_KEYCHAIN_PROFILE=<notarytool keychain profile> \
#          packaging/macos/sign-release.sh in.dmg out.dmg work-dir
# work-dir must not exist yet. It keeps the signed app and is left in place.
#
# Never interrupt this script: killing a keychain client while macOS shows a
# dialog can lock the login keychain.
set -eu

usage="usage: sign-release.sh in.dmg out.dmg work-dir"
# shellcheck disable=SC1007
HERE=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
IN=${1:?$usage}
OUT=${2:?$usage}
WORK=${3:?$usage}
: "${SIGN_IDENTITY:?set SIGN_IDENTITY}" "${NOTARY_KEYCHAIN_PROFILE:?set NOTARY_KEYCHAIN_PROFILE}"

mkdir "$WORK"
hdiutil attach -readonly -nobrowse -mountpoint "$WORK/mnt" "$IN" >/dev/null
ditto "$WORK/mnt/Ether.app" "$WORK/Ether.app"
hdiutil detach "$WORK/mnt" >/dev/null

"$HERE/sign-app.sh" "$WORK/Ether.app"
"$HERE/build-dmg.sh" "$WORK/Ether.app" "$OUT"
