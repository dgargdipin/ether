#!/bin/sh
# Print the GitHub release page body for a version: the release notes with a
# generated "Which file do I download?" table after the title.
#
#   scripts/release-page-notes.sh 0.3.30 release-notes/v0.3.30.md > body.md
#
# The table lists only the files on the release page. Update binaries, the
# signed update feed and the Blu-ray Java runtime live on the "channels"
# release, where Ether downloads them itself. Notes that already contain the
# table are printed unchanged. The update feed embeds the notes without it.
set -eu

if [ "$#" -ne 2 ]; then
  echo "usage: $0 VERSION NOTES_FILE" >&2
  exit 2
fi
version=${1#v}
notes=$2
case "$version" in
  "" | *[!0-9A-Za-z.-]*)
    echo "release-page-notes: bad version '$1'" >&2
    exit 2
    ;;
esac
if [ ! -s "$notes" ]; then
  echo "release-page-notes: $notes is missing or empty" >&2
  exit 1
fi
if grep -q '^## Which file do I download?' "$notes"; then
  cat "$notes"
  exit 0
fi

table() {
  cat <<EOF
## Which file do I download?

| You're on | Download |
|---|---|
| **Windows** | \`EtherSetup-$version.exe\`, the installer (service, tray app, uninstaller). Portable: \`ether_${version}_windows_amd64.zip\` (or \`_arm64\`). |
| **macOS** (Apple silicon and Intel) | \`Ether-$version.dmg\` |
| **Debian / Ubuntu** | \`ether_${version}_linux_amd64.deb\` (or \`_arm64\`) |
| **Fedora / RHEL** | \`ether_${version}_linux_amd64.rpm\` (or \`_arm64\`) |
| **Other Linux** | \`ether_${version}_linux_amd64.tar.gz\` (or \`_arm64\`) |
| **Docker** | \`ghcr.io/braedonsaunders/ether:$version\`. See the [hosting guide](https://github.com/braedonsaunders/ether/blob/main/docs/hosting.md). |

\`checksums.txt\` lists the SHA-256 of each download above.

EOF
}

# Keep the notes' "# Ether vX" title (and the blank line after it) first.
first=$(sed -n '1p' "$notes")
case "$first" in
  "# "*)
    printf '%s\n\n' "$first"
    table
    sed '1d' "$notes" | sed '/./,$!d'
    ;;
  *)
    table
    cat "$notes"
    ;;
esac
