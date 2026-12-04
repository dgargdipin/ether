# Disc Menu CI Fixtures (`testdata/disc`)

Tiny, deterministic, license-clean synthetic disc fixtures for CI and unit/integration tests across the DVD VM, DVD render, HDMV VM, HDMV IG render, and ISO analysis packages.

All video, audio, palette, and subpicture content is 100% synthetically generated (solid color frames, SMPTE bars, sine tones, procedural rectangles). No copyrighted media and no decryption code or keys exist anywhere in these fixtures.

---

## 1. Synthetic DVD-Video Fixture (`testdata/disc/dvd/`)

- **Folder form:** `testdata/disc/dvd/VIDEO_TS/` (`VIDEO_TS.IFO`, `VIDEO_TS.BUP`, `VIDEO_TS.VOB`, `VTS_01_0.IFO`, `VTS_01_0.BUP`, `VTS_01_0.VOB`, `VTS_01_1.VOB`)
- **ISO form:** `testdata/disc/dvd/fixture.iso` (ISO 9660 volume label `ETHER_DVD_FIXTURE`, readable by `internal/iso.Analyze`)
- **Video standard:** NTSC 4:3 (`720×480`, 29.97 fps MPEG-2 + 48 kHz stereo AC-3)
- **Generator:** `testdata/disc/scripts/gen_dvd.sh` (uses `ffmpeg`, `spumux`, `dvdauthor`, `python3`, and `testdata/disc/cmd/packiso`)

### Structure & Expected Navigation Flows

1. **First Play (`start: "firstPlay"`):**
   - `VIDEO_TS.IFO` First Play PGC executes `JumpSS VMGM menu 1` (`entry="title"`).
   - Enters **VMGM Menu 1** (`VIDEO_TS.VOB`, cell `still_time = 0xFF` infinite still, 1 SPU stream `0x20`, NAV PCI/DSI HLI with 2 buttons):
     - **Button 1** (`number: 1`, rect `x=120, y=160, w=240, h=60`, `up=2, down=2, left=1, right=1`): command `JumpTT 1` → enters `play` mode for **Title 1** (VTS 1, PGC 1, 2 chapters at `00:00:00` and `00:00:01`, ~2s SMPTE bars + 440 Hz tone).
     - **Button 2** (`number: 2`, rect `x=120, y=260, w=240, h=60`, `up=1, down=1, left=2, right=2`): command `JumpSS VTS 1 menu 1` (root) → transitions to **VTS 1 Root Menu**.
2. **VTS 1 Root Menu (`VTS_01_0.VOB`, cell `still_time = 0xFF`, 3 buttons):**
   - **Button 1** (`number: 1`, rect `x=100, y=140, w=240, h=60`, `up=3, down=2`): command `JumpVTS_PTT title=1 ptt=1` → enters `play` mode for **Title 1, Chapter 1**.
   - **Button 2** (`number: 2`, rect `x=100, y=220, w=240, h=60`, `up=1, down=3`): command `JumpVTS_TT 2` → enters `play` mode for **Title 2** (VTS 1, PGC 2, 1 chapter, ~1s green card + 660 Hz tone).
   - **Button 3** (`number: 3`, rect `x=100, y=300, w=240, h=60`, `up=2, down=1`): command `JumpSS VMGM menu 1` → returns to **VMGM Menu 1**.
3. **Playback completion (`action: "playback", event: "ended"`):**
   - Both Title 1 and Title 2 have post-command `CallSS VMGM menu 1` → returns cleanly to **VMGM Menu 1** (`mode: "scene"`).
4. **Top Menu (`start: "topMenu"` or `key: "topMenu"`):**
   - Jumps directly to **VMGM Menu 1** (`mode: "scene"`).

---

## 2. Synthetic HDMV IG Blu-ray Fixture (`testdata/disc/hdmv/`)

- **Folder form:** `testdata/disc/hdmv/BDMV/`
  - `BDMV/index.bdmv` (`INDX0200`)
  - `BDMV/MovieObject.bdmv` (`MOBJ0200`)
  - `BDMV/PLAYLIST/00000.mpls` (Top Menu playlist, 1.0s `45000..90000`, `still_mode=2`, video `0x1011` + IG `0x1400`)
  - `BDMV/PLAYLIST/00001.mpls` (Main Feature playlist, 2.0s `45000..135000`, 2 chapter marks, video `0x1011` + popup IG `0x1400`; longest playlist selected by `internal/iso.ResolveMainFeature`)
  - `BDMV/PLAYLIST/00002.mpls` (Bonus Clip playlist, 1.0s `45000..90000`, 1 chapter mark, video `0x1011`)
  - `BDMV/CLIPINF/00000.clpi`, `00001.clpi`, `00002.clpi` (`HDMV0200`)
  - `BDMV/STREAM/00000.m2ts` (192-byte BDAV M2TS: PAT `0x0000`, PMT `0x0100` with `HDMV` registration, H.264 `0x1011`, Top Menu IG `0x1400`)
  - `BDMV/STREAM/00001.m2ts` (192-byte BDAV M2TS: PAT, PMT, H.264 `0x1011`, Popup Menu IG `0x1400`)
  - `BDMV/STREAM/00002.m2ts` (192-byte BDAV M2TS: PAT, PMT, H.264 `0x1011`)
  - `BDMV/AUXDATA/sound.bdmv` (`BCLK0100`: 2 synthetic 48 kHz 16-bit mono LPCM clips — sound `0` = 20 ms 880 Hz select click, sound `1` = 40 ms 1320 Hz activate chime)
- **ISO form:** `testdata/disc/hdmv/fixture.iso` (ISO 9660 volume label `ETHER_HDMV_FIXTURE`, readable by `internal/iso.Analyze`)
- **Video coordinate space:** `1920×1080`, 16:9, 23.976 fps H.264 (`profile=high`, `level=4.1`)
- **Generator:** `testdata/disc/scripts/gen_hdmv.sh` + pure-Go `testdata/disc/cmd/genhdmv`

### Structure & Expected Navigation Flows

1. **First Play / Top Menu (`start: "firstPlay"` or `"topMenu"`):**
   - `index.bdmv` maps both `FirstPlayback` and `TopMenu` to HDMV interactive **MovieObject 0**.
   - MovieObject 0 runs `PlayPL 0` (`00000.mpls` → `00000.m2ts`), then loops with `JumpTitle 0`.
   - `00000.m2ts` PID `0x1400` carries a complete IG display set (`ICS 0x18` with `stream_model=0, ui_model=0`, `PDS 0x14`, 6 RLE `ODS 0x15` objects `0..5`, `END 0x80`):
     - **Page 0 (Main Menu, `default_selected_button=1`, `palette_id=0`):**
       - **Button 1** (`id=1`, `number=1`, rect `x=160, y=720, w=280, h=72`, `up=2, down=2, left=1, right=1`, `selectSound=0`, `activateSound=1`, ODS `0/1/2`): command `JumpTitle 1` → MovieObject 1 → `PlayPL 1` (`00001.mpls`, `mode: "play"`, `menus: {top: true, popup: true}`, 2 chapters).
       - **Button 2** (`id=2`, `number=2`, rect `x=160, y=820, w=280, h=72`, `up=1, down=1, left=2, right=2`, `selectSound=0`, `activateSound=1`, ODS `3/4/5`): command `SetButtonPage(page=1, button=1)` → switches IG scene to **Page 1**.
     - **Page 1 (Extras / Submenu, `default_selected_button=1`, `palette_id=0`):**
       - **Button 1** (`id=1`, `number=1`, rect `x=160, y=720, w=280, h=72`): command `JumpTitle 2` → MovieObject 2 → `PlayPL 2` (`00002.mpls`, `mode: "play"`, `menus: {top: true, popup: false}`, 1 chapter).
       - **Button 2** (`id=2`, `number=2`, rect `x=160, y=820, w=280, h=72`): command `SetButtonPage(page=0, button=1)` → returns to **Page 0**.
2. **Popup Menu during Title 1 Playback (`key: "popupMenu"` while playing `00001.mpls`):**
   - `00001.m2ts` PID `0x1400` carries a Popup IG display set (`ui_model=1`, `overlay: true`):
     - **Page 0 (Popup Overlay, `default_selected_button=1`, `palette_id=0`):**
       - **Button 1** (`id=1`, `number=1`, rect `x=120, y=900, w=240, h=64`, `left=2, right=2`, `selectSound=0`, `activateSound=1`, ODS `0/1/2`): command `PopupOff` → dismisses overlay and resumes `play` mode.
       - **Button 2** (`id=2`, `number=2`, rect `x=400, y=900, w=240, h=64`, `left=1, right=1`, `selectSound=0`, `activateSound=1`, ODS `3/4/5`): command `JumpTitle 0` → exits playback to **Top Menu**.
3. **Playback completion (`action: "playback", event: "ended"`):**
   - Both MovieObject 1 and MovieObject 2 execute `JumpTitle 0` after `PlayPL` finishes → returns cleanly to **Top Menu**.

---

## Licensing & NOTICE Notes

- **Fixture data (`testdata/disc/dvd/`, `testdata/disc/hdmv/`):** 100% synthetically generated test patterns and binary structures authored for this repository (no third-party media assets).
- **Authoring tools (build-time only, NOT linked into or distributed with Ether):**
  - `dvdauthor` / `spumux` (GPL-2.0-or-later) — used offline by `gen_dvd.sh` to generate `testdata/disc/dvd/`.
  - `ffmpeg` / `libx264` — used offline by `gen_dvd.sh` and `gen_hdmv.sh` to encode synthetic colorbars/test frames.
- **Specification reference:** Binary layouts verified against the public Blu-ray Disc format and VideoLAN `libbluray` (LGPL-2.1-or-later; not linked into Ether's pure-Go `CGO_ENABLED=0` binary).
