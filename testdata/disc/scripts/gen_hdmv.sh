#!/usr/bin/env bash
# Reproducible generator for the synthetic HDMV IG Blu-ray CI fixture (testdata/disc/hdmv).
# Produces license-clean synthetic 1080p H.264 video via ffmpeg and builds BDMV/ + fixture.iso
# via pure-Go testdata/disc/cmd/genhdmv.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/../../.." && pwd)"
OUT_DIR="${ROOT_DIR}/testdata/disc/hdmv"
WORK_DIR="${HOME}/.scratch/tmp/ether-gen-hdmv-$$"
trap 'rm -rf "${WORK_DIR}"' EXIT

mkdir -p "${WORK_DIR}" "${OUT_DIR}"

# Generate tiny synthetic 1920x1080 @ 23.976fps H.264 Annex-B elementary streams.
# Low CRF/single-color + colorbars compress to just a few kilobytes each.
ffmpeg -y -hide_banner -loglevel error \
  -f lavfi -i "color=c=0x101830:s=1920x1080:r=24000/1001:d=1" \
  -c:v libx264 -profile:v high -level 4.1 -pix_fmt yuv420p -g 24 -bf 0 -crf 36 \
  -x264-params "aud=1:nal-hrd=vbr:vbv-maxrate=4000:vbv-bufsize=4000" \
  -f h264 "${WORK_DIR}/menu.h264"

ffmpeg -y -hide_banner -loglevel error \
  -f lavfi -i "smptebars=s=1920x1080:r=24000/1001:d=2" \
  -c:v libx264 -profile:v high -level 4.1 -pix_fmt yuv420p -g 24 -bf 0 -crf 36 \
  -x264-params "aud=1:nal-hrd=vbr:vbv-maxrate=4000:vbv-bufsize=4000" \
  -f h264 "${WORK_DIR}/feature.h264"

ffmpeg -y -hide_banner -loglevel error \
  -f lavfi -i "color=c=0x185038:s=1920x1080:r=24000/1001:d=1" \
  -c:v libx264 -profile:v high -level 4.1 -pix_fmt yuv420p -g 24 -bf 0 -crf 36 \
  -x264-params "aud=1:nal-hrd=vbr:vbv-maxrate=4000:vbv-bufsize=4000" \
  -f h264 "${WORK_DIR}/bonus.h264"

go run "${ROOT_DIR}/testdata/disc/cmd/genhdmv" \
  -out "${OUT_DIR}" \
  -menu-h264 "${WORK_DIR}/menu.h264" \
  -feature-h264 "${WORK_DIR}/feature.h264" \
  -bonus-h264 "${WORK_DIR}/bonus.h264"

ls -lh "${OUT_DIR}"
find "${OUT_DIR}/BDMV" -type f -exec ls -lh {} + | sort -k9
