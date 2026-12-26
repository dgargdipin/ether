#!/usr/bin/env bash
# Materialize the train's immutable notes for a tag on the verified code commit.
# Manually prepared releases keep reading their checked-in notes.
set -euo pipefail

tag="${1:?release tag required}"
if [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.0-beta\.[1-9][0-9]*$ ]]; then
  ref="refs/tags/$tag"
  marker="$(git for-each-ref --format='%(contents:subject)' "$ref")"
  if [[ "$marker" == "Ether beta train release notes" ]]; then
    notes="$(git for-each-ref --format='%(contents:body)' "$ref")"
    test -n "$notes"
    path="release-notes/$tag.md"
    # GoReleaser validates the tagged Git checkout before building. The
    # generated Markdown still needs to be on disk for go:embed.
    if git ls-files --error-unmatch -- "$path" >/dev/null 2>&1; then
      git update-index --assume-unchanged -- "$path"
    else
      printf '/%s\n' "$path" >> "$(git rev-parse --git-path info/exclude)"
    fi
    printf '%s\n' "$notes" > "$path"
    bytes=$(wc -c < "$path")
    if [ "$bytes" -gt 65536 ]; then
      echo "::error::$path is ${bytes} bytes and exceeds the 65536-byte limit. Trim the beta notes before tagging." >&2
      exit 1
    fi
  fi
fi
