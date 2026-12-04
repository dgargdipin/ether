#!/usr/bin/env bash
# Reproducible generator for the synthetic DVD-Video CI fixture (testdata/disc/dvd).
# Produces license-clean synthetic media using ffmpeg, spumux, dvdauthor, and Go isotest.
#
# Requirements: ffmpeg, spumux, dvdauthor (GPL-2.0-or-later authoring tools; not linked into Ether), python3, go.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/../../.." && pwd)"
OUT_DIR="${ROOT_DIR}/testdata/disc/dvd"
WORK_DIR="${HOME}/.scratch/tmp/ether-gen-dvd-$$"
trap 'rm -rf "${WORK_DIR}"' EXIT

mkdir -p "${WORK_DIR}" "${OUT_DIR}"
rm -rf "${OUT_DIR}/VIDEO_TS" "${OUT_DIR}/AUDIO_TS" "${OUT_DIR}/fixture.iso"

export VIDEO_FORMAT=NTSC

# 1. Generate 4-color RGBA PNG subpicture layers (720x480) for VMGM (2 buttons) and VTSM (3 buttons).
python3 - "${WORK_DIR}" <<'PY'
import os, struct, zlib, sys

work = sys.argv[1]
W, H = 720, 480

def write_png(path, rgba_rows):
    def chunk(tag, data):
        return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", zlib.crc32(tag + data) & 0xffffffff)
    raw = b"".join(b"\x00" + row for row in rgba_rows)
    ihdr = struct.pack(">IIBBBBB", W, H, 8, 6, 0, 0, 0) # 8-bit RGBA
    png = b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", ihdr) + chunk(b"IDAT", zlib.compress(raw, 9)) + chunk(b"IEND", b"")
    with open(path, "wb") as f:
        f.write(png)

def make_layer(rects, border_rgba, fill_rgba):
    # Start fully transparent
    grid = [bytearray(W * 4) for _ in range(H)]
    for (x0, y0, x1, y1) in rects:
        for y in range(y0, y1):
            row = grid[y]
            for x in range(x0, x1):
                is_border = (x - x0 < 4) or (x1 - 1 - x < 4) or (y - y0 < 4) or (y1 - 1 - y < 4)
                c = border_rgba if is_border else fill_rgba
                o = x * 4
                row[o:o+4] = bytes(c)
    return [bytes(r) for r in grid]

vmgm_rects = [
    (120, 160, 360, 220), # btn1: Play Movie
    (120, 260, 360, 320), # btn2: Chapters / VTSM
]
write_png(os.path.join(work, "vmgm_normal.png"), make_layer(vmgm_rects, (220, 220, 220, 255), (40, 80, 160, 200)))
write_png(os.path.join(work, "vmgm_highlight.png"), make_layer(vmgm_rects, (255, 230, 0, 255), (0, 180, 220, 220)))
write_png(os.path.join(work, "vmgm_select.png"), make_layer(vmgm_rects, (255, 255, 255, 255), (40, 200, 80, 255)))

vtsm_rects = [
    (100, 140, 340, 200), # ch1: Title 1 Chapter 1
    (100, 220, 340, 280), # ch2: Title 2
    (100, 300, 340, 360), # back: Back to VMGM Top Menu
]
write_png(os.path.join(work, "vtsm_normal.png"), make_layer(vtsm_rects, (200, 200, 200, 255), (60, 60, 120, 200)))
write_png(os.path.join(work, "vtsm_highlight.png"), make_layer(vtsm_rects, (255, 200, 0, 255), (220, 120, 0, 220)))
write_png(os.path.join(work, "vtsm_select.png"), make_layer(vtsm_rects, (255, 255, 255, 255), (40, 200, 80, 255)))
PY

# 2. Synthesize tiny NTSC 4:3 DVD-compliant MPEG-2 PS clips with ffmpeg (purely generated video+audio).
# Keep bitrates very low so total fixture size stays well under 1 MB.
ffmpeg -y -hide_banner -loglevel error \
  -f lavfi -i "color=c=0x102040:s=720x480:r=30000/1001:d=1" \
  -f lavfi -i "anullsrc=r=48000:cl=stereo" -t 1 \
  -target ntsc-dvd -aspect 4:3 -b:v 400k -maxrate 600k -bufsize 1835k -b:a 64k \
  "${WORK_DIR}/vmgm_raw.mpg"

ffmpeg -y -hide_banner -loglevel error \
  -f lavfi -i "color=c=0x201830:s=720x480:r=30000/1001:d=1" \
  -f lavfi -i "anullsrc=r=48000:cl=stereo" -t 1 \
  -target ntsc-dvd -aspect 4:3 -b:v 400k -maxrate 600k -bufsize 1835k -b:a 64k \
  "${WORK_DIR}/vtsm_raw.mpg"

ffmpeg -y -hide_banner -loglevel error \
  -f lavfi -i "smptebars=s=720x480:r=30000/1001:d=2" \
  -f lavfi -i "sine=frequency=440:sample_rate=48000:duration=2" \
  -target ntsc-dvd -aspect 4:3 -b:v 500k -maxrate 800k -bufsize 1835k -b:a 64k -ac 2 \
  "${WORK_DIR}/title1.mpg"

ffmpeg -y -hide_banner -loglevel error \
  -f lavfi -i "color=c=0x186040:s=720x480:r=30000/1001:d=1" \
  -f lavfi -i "sine=frequency=660:sample_rate=48000:duration=1" \
  -target ntsc-dvd -aspect 4:3 -b:v 400k -maxrate 600k -bufsize 1835k -b:a 64k -ac 2 \
  "${WORK_DIR}/title2.mpg"

# 3. Mux subpicture buttons into menu MPEG-PS streams using spumux.
cat > "${WORK_DIR}/vmgm_spu.xml" <<EOF
<subpictures format="NTSC">
  <stream>
    <spu start="00:00:00.0" force="yes"
         image="${WORK_DIR}/vmgm_normal.png"
         highlight="${WORK_DIR}/vmgm_highlight.png"
         select="${WORK_DIR}/vmgm_select.png">
      <button name="btn1" x0="120" y0="160" x1="360" y1="220" up="btn2" down="btn2" left="btn1" right="btn1"/>
      <button name="btn2" x0="120" y0="260" x1="360" y1="320" up="btn1" down="btn1" left="btn2" right="btn2"/>
    </spu>
  </stream>
</subpictures>
EOF

cat > "${WORK_DIR}/vtsm_spu.xml" <<EOF
<subpictures format="NTSC">
  <stream>
    <spu start="00:00:00.0" force="yes"
         image="${WORK_DIR}/vtsm_normal.png"
         highlight="${WORK_DIR}/vtsm_highlight.png"
         select="${WORK_DIR}/vtsm_select.png">
      <button name="ch1"  x0="100" y0="140" x1="340" y1="200" up="back" down="ch2"  left="ch1"  right="ch1"/>
      <button name="ch2"  x0="100" y0="220" x1="340" y1="280" up="ch1"  down="back" left="ch2"  right="ch2"/>
      <button name="back" x0="100" y0="300" x1="340" y1="360" up="ch2"  down="ch1"  left="back" right="back"/>
    </spu>
  </stream>
</subpictures>
EOF

spumux -m dvd -s 0 "${WORK_DIR}/vmgm_spu.xml" < "${WORK_DIR}/vmgm_raw.mpg" > "${WORK_DIR}/vmgm_menu.mpg"
spumux -m dvd -s 0 "${WORK_DIR}/vtsm_spu.xml" < "${WORK_DIR}/vtsm_raw.mpg" > "${WORK_DIR}/vtsm_menu.mpg"

# 4. Author VIDEO_TS/ with dvdauthor (writes real IFO/BUP + NAV PCI/DSI + HLI buttons + VM commands).
# Put pause="inf" on the menu <vob> elements so dvdauthor writes 0xFF into the cell still_time field.
cat > "${WORK_DIR}/dvdauthor.xml" <<EOF
<dvdauthor dest="${OUT_DIR}">
  <vmgm>
    <fpc>jump vmgm menu 1;</fpc>
    <menus lang="en">
      <video format="ntsc" aspect="4:3" resolution="720x480"/>
      <pgc entry="title">
        <vob file="${WORK_DIR}/vmgm_menu.mpg" pause="inf"/>
        <button name="btn1">jump title 1;</button>
        <button name="btn2">jump titleset 1 menu;</button>
      </pgc>
    </menus>
  </vmgm>
  <titleset>
    <menus lang="en">
      <video format="ntsc" aspect="4:3" resolution="720x480"/>
      <pgc entry="root">
        <vob file="${WORK_DIR}/vtsm_menu.mpg" pause="inf"/>
        <button name="ch1">jump title 1 chapter 1;</button>
        <button name="ch2">jump title 2;</button>
        <button name="back">jump vmgm menu 1;</button>
      </pgc>
    </menus>
    <titles>
      <video format="ntsc" aspect="4:3" resolution="720x480"/>
      <pgc>
        <vob file="${WORK_DIR}/title1.mpg" chapters="00:00:00,00:00:01"/>
        <post>call vmgm menu 1;</post>
      </pgc>
      <pgc>
        <vob file="${WORK_DIR}/title2.mpg" chapters="00:00:00"/>
        <post>call vmgm menu 1;</post>
      </pgc>
    </titles>
  </titleset>
</dvdauthor>
EOF

dvdauthor -x "${WORK_DIR}/dvdauthor.xml"
rm -rf "${OUT_DIR}/AUDIO_TS"

# 5. Package VIDEO_TS/ into a deterministic ISO 9660 disc image readable by internal/iso.Analyze.
go run "${ROOT_DIR}/testdata/disc/cmd/packiso" -label "ETHER_DVD_FIXTURE" -dir "${OUT_DIR}" -out "${OUT_DIR}/fixture.iso"

ls -lh "${OUT_DIR}" "${OUT_DIR}/VIDEO_TS"
