#!/bin/bash
# check-signed-dmg.sh: accept a signed DMG only when it is CI's own build with
# our signature and Apple's notarisation on it. Changes neither DMG.
#
# Usage: packaging/macos/check-signed-dmg.sh ci.dmg signed.dmg TEAMID work-dir
# work-dir must not exist yet and is left in place. Any problem exits non-zero.
set -euo pipefail

usage="usage: check-signed-dmg.sh ci.dmg signed.dmg TEAMID work-dir"
CI=${1:?$usage}
SIGNED=${2:?$usage}
TEAM=${3:?$usage}
WORK=${4:?$usage}
BINS=(MacOS/ether-tray Resources/ether Resources/ffmpeg Resources/ffprobe Resources/dovi_tool)

fail() { echo "check-signed-dmg: $*" >&2; exit 1; }

mkdir "$WORK"
detach() {
  hdiutil detach "$WORK/ci" >/dev/null 2>&1 || true
  hdiutil detach "$WORK/signed" >/dev/null 2>&1 || true
}
trap detach EXIT
hdiutil attach -readonly -nobrowse -mountpoint "$WORK/ci" "$CI" >/dev/null
hdiutil attach -readonly -nobrowse -mountpoint "$WORK/signed" "$SIGNED" >/dev/null

# Developer ID Application certificates of this team only: Apple's root, the
# Developer ID intermediate, the Developer ID Application leaf, our team.
rule="anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and certificate leaf[subject.OU] = \"$TEAM\""
APP="$WORK/signed/Ether.app"
codesign --verify --strict -R="$rule" "$SIGNED" || fail "the DMG is not signed by $TEAM"
codesign --verify --deep --strict -R="$rule" "$APP" || fail "Ether.app is not signed by $TEAM"
for bin in "${BINS[@]}"; do
  file="$APP/Contents/$bin"
  codesign --verify --strict -R="$rule" "$file" || fail "$bin is not signed by $TEAM"
  info=$(codesign -dv "$file" 2>&1)
  [[ "$info" =~ flags=0x[0-9a-f]+\(([a-z,]*,)?runtime ]] || fail "$bin has no hardened runtime"
  codesign -d --entitlements - --xml "$file" 2>/dev/null > "$WORK/entitlements" || true
  keys=$(grep -o '<key>[^<]*</key>' "$WORK/entitlements" | tr -d '\n' || true)
  want=""
  if [ "$bin" = Resources/ether ]; then
    want="<key>com.apple.security.cs.allow-unsigned-executable-memory</key>"
  fi
  [ "$keys" = "$want" ] || fail "$bin has unexpected entitlements: ${keys:-none}"
done
echo "ok signatures, hardened runtime and entitlements ($TEAM)"

xcrun stapler validate "$SIGNED" >/dev/null || fail "no notarisation ticket on the DMG"
xcrun stapler validate "$APP" >/dev/null || fail "no notarisation ticket on Ether.app"
spctl --assess --type open --context context:primary-signature "$SIGNED" || fail "Gatekeeper refuses the DMG"
spctl --assess --type execute "$APP" || fail "Gatekeeper refuses Ether.app"
echo "ok notarised, stapled and accepted by Gatekeeper"

# Same bytes as CI's build apart from signatures and tickets. Both copies get
# the same fresh ad-hoc signature, which leaves everything signed comparable.
listing() { (cd "$1" && find . ! -path './.Trashes*' ! -path './.fseventsd*' \
  ! -path './Ether.app/Contents/CodeResources' ! -path './Ether.app/Contents/_CodeSignature*' \
  -exec stat -f '%Sp %N' {} + | LC_ALL=C sort -k2); }
listing "$WORK/ci" > "$WORK/ci.list"
listing "$WORK/signed" > "$WORK/signed.list"
diff "$WORK/ci.list" "$WORK/signed.list" || fail "the DMGs hold different files or modes"
[ "$(readlink "$WORK/signed/Applications")" = /Applications ] || fail "the Applications link points elsewhere"
for side in ci signed; do
  mkdir "$WORK/plain-$side"
  ditto "$WORK/$side/Ether.app" "$WORK/plain-$side/Ether.app"
  for bin in "${BINS[@]}"; do
    # A main executable signed in place would seal its bundle; compare it as
    # a loose file.
    cp "$WORK/$side/Ether.app/Contents/$bin" "$WORK/plain-$side/${bin##*/}"
    codesign --remove-signature "$WORK/plain-$side/${bin##*/}"
    codesign --force --sign - --identifier compare "$WORK/plain-$side/${bin##*/}" 2>/dev/null
  done
done
for bin in "${BINS[@]}"; do
  cmp "$WORK/plain-ci/${bin##*/}" "$WORK/plain-signed/${bin##*/}" || fail "$bin is not CI's build"
done
(cd "$WORK/ci" && find . -type f ! -path './.Trashes*' ! -path './.fseventsd*' | LC_ALL=C sort) > "$WORK/files"
while IFS= read -r file; do
  case "$file" in
    ./Ether.app/Contents/_CodeSignature/* | ./Ether.app/Contents/CodeResources) continue ;;
    ./Ether.app/Contents/MacOS/ether-tray | ./Ether.app/Contents/Resources/ether) continue ;;
    ./Ether.app/Contents/Resources/ffmpeg | ./Ether.app/Contents/Resources/ffprobe) continue ;;
    ./Ether.app/Contents/Resources/dovi_tool) continue ;;
  esac
  cmp "$WORK/ci/$file" "$WORK/signed/$file" || fail "$file is not CI's file"
done < "$WORK/files"
echo "ok same contents as CI's build"

# The hardened runtime must let plugins compile and run.
server="$APP/Contents/Resources/ether"
"$server" version || fail "the server does not start"
"$server" plugin new catalogue --lang js "$WORK/plugin" >/dev/null || fail "could not create the test plugin"
# The server binary compiles and runs the plugin itself, which is exactly what
# the hardened runtime kills when the entitlement is missing.
"$server" plugin test "$WORK/plugin" || fail "the signed server cannot run a plugin"
echo "ok the signed server runs a plugin"
