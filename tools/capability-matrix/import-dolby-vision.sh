#!/usr/bin/env bash
# Import Dolby's published Sol Levante playback test inputs on the lab host.
set -euo pipefail

if [[ $# != 1 ]]; then
  echo "Usage: $0 OUTPUT_DIRECTORY" >&2
  exit 2
fi

output=$1
mkdir -p "$output"
scratch=$(mktemp -d "$output/.dolby.XXXXXXXX")
trap 'rm -r -- "$scratch"' EXIT
revision=957c53ac160e11ae581aa1f4fe811a8ad6cf27df
source_url="https://media.githubusercontent.com/media/DolbyLaboratories/dolby-vision-contents/$revision/SolLevante_Netflix"

import_clip() {
  local label=$1 source=$2 sha=$3 profile=$4 compatibility=$5
  local input="$scratch/source.mp4" clip="$scratch/clip.mp4"
  curl --fail --silent --show-error --location --retry 2 --max-time 180 \
    "$source_url/${source}_1920x1080%4024fps_0_6313.mp4" -o "$input"
  printf '%s  %s\n' "$sha" "$input" | sha256sum -c --status
  ffmpeg -nostdin -hide_banner -loglevel error -n -i "$input" \
    -f lavfi -i 'aevalsrc=0.05*sin(2*PI*440*t)|0.05*sin(2*PI*660*t):s=48000:d=20:c=stereo' \
    -map 0:v:0 -map 1:a:0 -t 20 -c:v copy -c:a aac -strict unofficial -movflags +faststart "$clip"
  ffprobe -v error -select_streams v:0 -show_streams -of json "$clip" |
    jq -e --argjson profile "$profile" --argjson compat "$compatibility" \
      '.streams[0].side_data_list | any(.dv_profile == $profile and .dv_bl_signal_compatibility_id == $compat and .rpu_present_flag == 1 and .el_present_flag == 0)' >/dev/null
  if [[ -e "$output/$label.mp4" ]]; then
    echo "Refusing to replace $output/$label.mp4" >&2
    exit 1
  fi
  mv "$clip" "$output/$label.mp4"
  echo "Verified $label"
}

import_clip 'Dolby Vision Profile 5 in MP4' BL_RPU_dvhe-05 \
  87fe0115f3002a621d2380a9f91852ef91a15854a446efe26de8744f77ef5346 5 0
import_clip 'Dolby Vision Profile 8.1 in MP4' BL_RPU_dvhe-08-mapDynamic1000-81 \
  5f9e9b1a6892853f95cad06a0c104bd0d857580ea0ea52bca2ef2034c1e11334 8 1
import_clip 'Dolby Vision Profile 8.4 in MP4' BL_RPU_dvhe-08-84 \
  d81d4c17958946796f30ca28a57776cee187a421649058767c8496cbc1e469bf 8 4
