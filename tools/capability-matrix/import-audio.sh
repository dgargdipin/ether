#!/usr/bin/env bash
# Add published FATE bitstreams containing actual object or lossless audio.
set -euo pipefail

if [[ $# != 1 ]]; then
  echo "Usage: $0 OUTPUT_DIRECTORY" >&2
  exit 2
fi

output=$1
base="$output/H.264 High 1080p in MKV.mkv"
scratch=$(mktemp -d "$output/.audio.XXXXXXXX")
trap 'rm -r -- "$scratch"' EXIT

import_audio() {
  local label=$1 path=$2 sha=$3 profile=$4 copies=$5
  local source="$scratch/${path##*/}" loop="$scratch/loop.${path##*.}" clip="$scratch/$label.mkv"
  curl --fail --silent --show-error --location --retry 2 --max-time 90 \
    "https://fate-suite.ffmpeg.org/$path" -o "$source"
  printf '%s  %s\n' "$sha" "$source" | sha256sum -c --status
  # Repeat complete elementary streams to keep the original coded frames and
  # fill the baseline video duration, including each stream's initial sync.
  local -a inputs=()
  for ((n=0; n<copies; n++)); do inputs+=("$source"); done
  cat "${inputs[@]}" > "$loop"
  ffmpeg -nostdin -hide_banner -loglevel error -n -i "$base" -i "$loop" \
    -map 0:v:0 -map 1:a:0 -t 20 -c copy "$clip"
  ffprobe -v error -select_streams a:0 -show_streams -show_packets -of json "$clip" |
    jq -e --arg profile "$profile" \
      '.streams[0].profile == $profile and (.packets[-1].pts_time | tonumber) >= 19.9' >/dev/null
  ffmpeg -nostdin -hide_banner -loglevel error -xerror -i "$clip" -map 0:a:0 -f null -
  if [[ -e "$output/Audio - $label.mkv" ]]; then
    echo "Refusing to replace $output/Audio - $label.mkv" >&2
    exit 1
  fi
  mv "$clip" "$output/Audio - $label.mkv"
  echo "Verified $label"
}

import_audio 'EAC3 Atmos' eac3/the_great_wall_7.1.eac3 \
  d698981ddc1c10e65d234dd6a02ff2b0f4c88787595c9d3e5adf7f097f2c9e50 'Dolby Digital Plus + Dolby Atmos' 4
import_audio 'DTS-HD MA' dts/master_audio_7.1_24bit.dts \
  227f1008f9529b2bdf937ce856d2562d0128162ac930e2579ef4b8fd7474ee18 'DTS-HD MA' 2
import_audio 'TrueHD Atmos' truehd/atmos.thd \
  020c9b9e67f80de105663af191740f8b60f550107c9f765b632f4cd5efb1c6ab 'Dolby TrueHD + Dolby Atmos' 200
