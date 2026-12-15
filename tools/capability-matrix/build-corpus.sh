#!/usr/bin/env bash
# Generate the synthetic source clips for the physical-device playback matrix.
set -euo pipefail

if [[ $# != 1 ]]; then
  echo "Usage: $0 OUTPUT_DIRECTORY" >&2
  exit 2
fi

output=$1
mkdir -p "$output"
scratch=$(mktemp -d "$output/.build.XXXXXXXX")
trap 'rm -r -- "$scratch"' EXIT

# Keep encoded pictures identical across container, audio, and subtitle variants.
ff() {
  ffmpeg -nostdin -hide_banner -loglevel error -n "$@"
}

encode_video() {
  local name=$1 size=$2 range=$3
  shift 3
  local source="testsrc2=size=${size}:rate=24:duration=20"
  local color='color_primaries=bt709:color_trc=bt709:colorspace=bt709'
  if [[ $range == pq || $range == hlg ]]; then
    # Neutral steps exercise the transfer function without claiming that SDR colors
    # re-tagged as HDR have been converted. Include steps above SDR reference white.
    source="nullsrc=size=${size}:rate=24:duration=20,format=yuv420p10le,geq=lum='64+82*floor(mod(X+N*4,W)*9/W)':cb=512:cr=512"
    local transfer=smpte2084
    if [[ $range == hlg ]]; then transfer=arib-std-b67; fi
    color="color_primaries=bt2020:color_trc=$transfer:colorspace=bt2020nc"
  fi
  ff -filter_threads 2 -f lavfi -i "$source,setparams=$color" -an -g 48 -threads:v 4 \
    "$@" "$scratch/$name.mkv"
}

# 1000-nit mastering display, D65, BT.2020 primaries, for HEVC and AV1 HDR10.
hevc_mastering='G(8500,39850)B(6550,2300)R(35400,14600)WP(15635,16450)L(10000000,50)'
av1_mastering='G(0.170,0.797)B(0.131,0.046)R(0.708,0.292)WP(0.3127,0.3290)L(1000,0.005)'
x264=(-c:v libx264 -preset ultrafast -profile:v high -pix_fmt yuv420p -crf 20)
# Ultrafast alone disables the coding tools which identify the H.264 High profile.
x264+=(-x264-params '8x8dct=1')
x265=(-c:v libx265 -preset ultrafast -crf 23)
x265_params='pools=4:frame-threads=2:log-level=error'
av1=(-c:v libsvtav1 -preset 12 -crf 32)
encode_video 'H.264 High 1080p' 1920x1080 sdr "${x264[@]}"
encode_video 'H.264 High 4K' 3840x2160 sdr "${x264[@]}"
for size in '1080p:1920x1080' '4K:3840x2160'; do
  encode_video "HEVC Main ${size%:*}" "${size#*:}" sdr "${x265[@]}" \
    -x265-params "$x265_params" -pix_fmt yuv420p
  encode_video "HEVC Main10 ${size%:*}" "${size#*:}" sdr "${x265[@]}" \
    -x265-params "$x265_params" -pix_fmt yuv420p10le
done
encode_video 'HEVC HDR10' 1920x1080 pq "${x265[@]}" -pix_fmt yuv420p10le \
  -x265-params "$x265_params:hdr10=1:master-display=$hevc_mastering:max-cll=1000,400"
encode_video 'HEVC HLG' 1920x1080 hlg "${x265[@]}" -pix_fmt yuv420p10le \
  -x265-params "$x265_params"
encode_video 'AV1 8-bit' 1920x1080 sdr "${av1[@]}" -pix_fmt yuv420p -svtav1-params lp=4
encode_video 'AV1 10-bit' 1920x1080 sdr "${av1[@]}" -pix_fmt yuv420p10le -svtav1-params lp=4
encode_video 'AV1 HDR10' 1920x1080 pq "${av1[@]}" -pix_fmt yuv420p10le \
  -svtav1-params "lp=4:mastering-display=$av1_mastering:content-light=1000,400"
encode_video 'VP9 Profile 2 HDR' 1920x1080 pq -c:v libvpx-vp9 -deadline realtime \
  -cpu-used 6 -row-mt 1 -crf 27 -b:v 0 -pix_fmt yuv420p10le

base="$scratch/H.264 High 1080p.mkv"
stereo='aevalsrc=0.05*sin(2*PI*440*t)|0.05*sin(2*PI*660*t):s=48000:d=20:c=stereo'
surround='aevalsrc=0.05*sin(2*PI*330*t)|0.05*sin(2*PI*440*t)|0.05*sin(2*PI*550*t)|0.03*sin(2*PI*60*t)|0.05*sin(2*PI*660*t)|0.05*sin(2*PI*770*t):s=48000:d=20:c=5.1'

for video in "$scratch/"*.mkv; do
  name=${video##*/}
  ff -i "$video" -f lavfi -i "$stereo" -map 0:v -map 1:a \
    -c:v copy -c:a aac "$output/${name%.mkv} in MKV.mkv"
done

for name in 'H.264 High 1080p' 'H.264 High 4K' 'HEVC Main 1080p' 'HEVC Main 4K' \
  'HEVC Main10 1080p' 'HEVC Main10 4K' 'HEVC HDR10' 'HEVC HLG' 'AV1 8-bit' \
  'AV1 10-bit' 'AV1 HDR10' 'VP9 Profile 2 HDR'; do
  mp4_flags=()
  case "$name" in
    HEVC*) mp4_flags=(-tag:v hvc1) ;;
  esac
  ff -i "$output/$name in MKV.mkv" -map 0:v -map 0:a -c copy "${mp4_flags[@]}" \
    -movflags +faststart "$output/$name in MP4.mp4"
  case "$name" in
    H.264*|HEVC*) ff -i "$output/$name in MKV.mkv" -map 0:v -map 0:a -c copy "$output/$name in TS.ts" ;;
  esac
done

audio_clip() {
  local label=$1 source=$2
  shift 2
  ff -i "$base" -f lavfi -i "$source" -map 0:v -map 1:a -c:v copy "$@" "$output/Audio - $label.mkv"
}
audio_clip AAC "$stereo" -c:a aac
audio_clip AC3 "$surround" -c:a ac3 -b:a 448k
audio_clip EAC3 "$surround" -c:a eac3 -b:a 640k
audio_clip TrueHD "$surround" -c:a truehd -strict experimental
audio_clip DTS "$surround" -c:a dca -strict experimental -b:a 1509k
audio_clip FLAC "$stereo" -c:a flac
audio_clip Opus "$stereo" -c:a libopus

cat > "$scratch/cue.srt" <<'SRT'
1
00:00:02,000 --> 00:00:18,000
Subtitles are visible.
SRT
ff -i "$scratch/cue.srt" -c:s ass "$scratch/cue.ass"
for format in SRT ASS; do
  case "$format" in
    SRT) cue="$scratch/cue.srt" ;;
    ASS) cue="$scratch/cue.ass" ;;
  esac
  ff -i "$output/H.264 High 1080p in MKV.mkv" -i "$cue" -map 0:v -map 0:a -map 1:s \
    -c copy -metadata:s:s:0 language=eng -disposition:s:0 0 "$output/Subtitles - $format.mkv"
done
