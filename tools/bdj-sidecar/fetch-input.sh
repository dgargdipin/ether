# shellcheck shell=sh
# Source this file after setting here to the recipe directory.
fetch_bdj_input() (
  name=$1
  dest=$2
  read -r sum url <<CHECKSUM
$(awk -v name="$name" 'substr($2, length($2) - length(name)) == "/" name { print }' "$here/build-inputs.sha256")
CHECKSUM
  if [ -z "$sum" ] || [ -z "$url" ]; then
    echo "No pinned BD-J input for $name" >&2
    exit 1
  fi
  if [ -n "${BDJ_INPUT_DIR:-}" ] && [ -f "$BDJ_INPUT_DIR/$name" ]; then
    cp "$BDJ_INPUT_DIR/$name" "$dest"
  else
    # Upstream hosts (Maven Central, Savannah) rate-limit or time out on
    # shared CI runners; retry each location, then fall back to the pinned
    # mirrors. The checksum below still decides what is accepted.
    urls="$url $(awk -v name="$name" '$1 == name { print $2 }' "$here/build-input-mirrors.txt" 2>/dev/null)"
    fetched=
    for _ in 1 2; do
      for u in $urls; do
        if curl -fsSL --retry 3 --retry-delay 10 --retry-all-errors --connect-timeout 20 --max-time 900 "$u" -o "$dest"; then
          fetched=1
          break 2
        fi
        echo "BD-J input $name: download from $u failed, trying the next location" >&2
      done
    done
    if [ -z "$fetched" ]; then
      echo "BD-J input $name: every download location failed" >&2
      exit 1
    fi
  fi
  printf '%s  %s\n' "$sum" "$dest" | sha256sum -c -
)
