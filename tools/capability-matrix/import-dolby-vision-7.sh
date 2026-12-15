#!/usr/bin/env bash
# Preserve both layers of FFmpeg FATE's Profile 7 test picture.
set -euo pipefail

if [[ $# != 1 ]]; then
  echo "Usage: $0 OUTPUT_DIRECTORY" >&2
  exit 2
fi

output=$1
scratch=$(mktemp -d "$output/.profile7.XXXXXXXX")
trap 'rm -r -- "$scratch"' EXIT
source="$scratch/p7.mkv"
curl --fail --silent --show-error --location --retry 2 --max-time 90 \
  'https://fate-suite.ffmpeg.org/mkv/dovi-p7-hvce.mkv' -o "$source"
printf '%s  %s\n' 3287bac8deade11e1c57bd65b9c7c8750a1e38e286666cbb4fa39eac264875df "$source" |
  sha256sum -c --status

ff() {
  ffmpeg -nostdin -hide_banner -loglevel error -n "$@"
}
ff -i "$source" -map 0:v:0 -c copy -bsf:v hevc_mp4toannexb -f hevc "$scratch/FEL.hevc"
dovi_tool -m 1 convert "$scratch/FEL.hevc" -o "$scratch/MEL.hevc"

for layer in FEL MEL; do
  # The FATE stream is one independently coded picture. Repeat the same
  # access unit before muxing so mkvmerge can detect both Dolby Vision layers.
  for ((frame=0; frame<12; frame++)); do cat "$scratch/$layer.hevc"; done > "$scratch/$layer-repeat.hevc"
  mkvmerge --quiet -o "$scratch/$layer-loop.mkv" --default-duration 0:24fps "$scratch/$layer-repeat.hevc"
  clip="$scratch/$layer.mkv"
  ff -stream_loop -1 -i "$scratch/$layer-loop.mkv" \
    -f lavfi -i 'aevalsrc=0.05*sin(2*PI*440*t)|0.05*sin(2*PI*660*t):s=48000:d=20:c=stereo' \
    -map 0:v:0 -map 1:a:0 -t 20 -c:v copy -c:a aac -strict unofficial "$clip"
  ffprobe -v error -select_streams v:0 -show_streams -show_format -of json "$clip" |
    jq -e '(.format.duration | tonumber) >= 19.9 and (.streams[0].side_data_list |
      any(.dv_profile == 7 and .bl_present_flag == 1 and .el_present_flag == 1 and .rpu_present_flag == 1))' >/dev/null
  ff -i "$clip" -map 0:v:0 -frames:v 1 -c copy -bsf:v hevc_mp4toannexb -f hevc "$scratch/check.hevc"
  dovi_tool extract-rpu "$scratch/check.hevc" -o "$scratch/check.rpu"
  dovi_tool info -i "$scratch/check.rpu" -s > "$scratch/check.txt"
  grep -Fq "Profile: 7 ($layer)" "$scratch/check.txt"
  rm -- "$scratch/check.hevc" "$scratch/check.rpu" "$scratch/check.txt"
  path="$output/Dolby Vision Profile 7 $layer in MKV.mkv"
  if [[ -e "$path" ]]; then
    echo "Refusing to replace $path" >&2
    exit 1
  fi
  mv "$clip" "$path"
  echo "Verified Dolby Vision Profile 7 $layer"
done
