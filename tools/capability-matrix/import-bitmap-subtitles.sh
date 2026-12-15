#!/usr/bin/env bash
# Add FFmpeg's published bitmap subtitle test streams to the synthetic video.
set -euo pipefail

if [[ $# != 1 ]]; then
  echo "Usage: $0 OUTPUT_DIRECTORY" >&2
  exit 2
fi

output=$1
base="$output/H.264 High 1080p in MKV.mkv"
scratch=$(mktemp -d "$output/.subtitles.XXXXXXXX")
trap 'rm -r -- "$scratch"' EXIT

fetch() {
  local path=$1 sha=$2 file="$scratch/${1##*/}"
  curl --fail --silent --show-error --location --retry 2 --max-time 60 \
    "https://samples.ffmpeg.org/sub/$path" -o "$file"
  printf '%s  %s\n' "$sha" "$file" | sha256sum -c --status
}

mux() {
  local label=$1 codec=$2 file=$3 offset=$4 clip="$scratch/$1.mkv"
  ffmpeg -nostdin -hide_banner -loglevel error -n -i "$base" -itsoffset "$offset" -i "$file" \
    -map 0:v:0 -map 0:a:0 -map 1:s:0 -t 20 -c copy -disposition:s:0 0 "$clip"
  ffprobe -v error -select_streams s:0 -show_data \
    -show_entries stream=codec_name,extradata:packet=pts_time -of json "$clip" |
    jq -e --arg codec "$codec" \
      '.streams[0].codec_name == $codec
       and ($codec != "dvd_subtitle" or (.streams[0].extradata | contains("palette:")))
       and (.packets | any((.pts_time | tonumber) > 0 and (.pts_time | tonumber) < 18))' >/dev/null
  if [[ -e "$output/Subtitles - $label.mkv" ]]; then
    echo "Refusing to replace $output/Subtitles - $label.mkv" >&2
    exit 1
  fi
  mv "$clip" "$output/Subtitles - $label.mkv"
  echo "Verified $label"
}

fetch PGS/supsample.mkv e6c8f93f57d0371603704d7e7b16933e6c4c5df669da42b42a2a84de881e0f27
fetch VOB/X.The.Movie.DVDivX-SChiZO.idx 07feb87437a346c145d4af410399a35196189f677193b689810812335fa2d12b
fetch VOB/X.The.Movie.DVDivX-SChiZO.sub f6365fb7b00e43281c158832c1a12e36f564913d889eb7f426c4f34cf17393d7
vobsub_index="$scratch/X.The.Movie.DVDivX-SChiZO.idx"
# The source index omits its palette. Put an explicit grayscale palette into
# the index so the Matroska track can initialize independent VobSub decoders.
awk '/^size:/ {
  print "palette: 000000, ffffff, aaaaaa, 555555, 111111, 222222, 333333, 444444, 666666, 777777, 888888, 999999, bbbbbb, cccccc, dddddd, eeeeee"
}
{ print }' "$vobsub_index" >"$scratch/with-palette.idx"
mv "$scratch/with-palette.idx" "$vobsub_index"
mux PGS hdmv_pgs_subtitle "$scratch/supsample.mkv" 1
mux VobSub dvd_subtitle "$vobsub_index" -101.603
