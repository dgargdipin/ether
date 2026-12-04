// Command genhdmv generates a minimal, spec-compliant, license-clean HDMV IG
// Blu-ray fixture under BDMV/ and packs it into fixture.iso.
//
// Structures generated (big-endian per BD-ROM Part 3 / libbluray):
//   - BDMV/index.bdmv          (INDX0200: FirstPlay=MO 0, TopMenu=MO 0, Title 1=MO 1, Title 2=MO 2)
//   - BDMV/MovieObject.bdmv    (MOBJ0200: MO 0 PlayPL 0; MO 1 PlayPL 1; MO 2 PlayPL 2)
//   - BDMV/PLAYLIST/00000.mpls (Top Menu playlist: clip 00000, video 0x1011 + IG 0x1400)
//   - BDMV/PLAYLIST/00001.mpls (Main Feature: clip 00001, 2 chapters, video 0x1011 + popup IG 0x1400)
//   - BDMV/PLAYLIST/00002.mpls (Bonus Clip: clip 00002, 1 chapter, video 0x1011)
//   - BDMV/CLIPINF/00000..2.clpi (HDMV0200 minimal clip info)
//   - BDMV/STREAM/00000.m2ts   (192-byte BDAV M2TS: PAT, PMT, H.264 0x1011, Top Menu IG 0x1400)
//   - BDMV/STREAM/00001.m2ts   (192-byte BDAV M2TS: PAT, PMT, H.264 0x1011, Popup Menu IG 0x1400)
//   - BDMV/STREAM/00002.m2ts   (192-byte BDAV M2TS: PAT, PMT, H.264 0x1011)
//   - BDMV/AUXDATA/sound.bdmv  (BCLK0100: 2 synthetic 48 kHz 16-bit mono LPCM button sounds)
//   - fixture.iso              (ISO 9660 image readable by internal/iso.Analyze)
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/braedonsaunders/ether/internal/iso/isotest"
)

func main() {
	outDir := flag.String("out", "", "output directory (will contain BDMV/ and fixture.iso)")
	menuH264 := flag.String("menu-h264", "", "path to H.264 Annex-B elementary stream for 00000.m2ts")
	featH264 := flag.String("feature-h264", "", "path to H.264 Annex-B elementary stream for 00001.m2ts")
	bonusH264 := flag.String("bonus-h264", "", "path to H.264 Annex-B elementary stream for 00002.m2ts")
	flag.Parse()

	if *outDir == "" || *menuH264 == "" || *featH264 == "" || *bonusH264 == "" {
		fmt.Fprintln(os.Stderr, "usage: genhdmv -out DIR -menu-h264 A -feature-h264 B -bonus-h264 C")
		os.Exit(2)
	}

	readFile := func(p string) []byte {
		b, err := os.ReadFile(p)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return b
	}

	menuES := readFile(*menuH264)
	featES := readFile(*featH264)
	bonusES := readFile(*bonusH264)

	files := []isotest.File{
		{Path: "BDMV/index.bdmv", Data: buildIndexBDMV()},
		{Path: "BDMV/MovieObject.bdmv", Data: buildMovieObjectBDMV()},
		{Path: "BDMV/PLAYLIST/00000.mpls", Data: buildMPLS("00000", 45000, 90000, true, 2, []uint32{45000})},
		{Path: "BDMV/PLAYLIST/00001.mpls", Data: buildMPLS("00001", 45000, 135000, true, 0, []uint32{45000, 90000})},
		{Path: "BDMV/PLAYLIST/00002.mpls", Data: buildMPLS("00002", 45000, 90000, false, 0, []uint32{45000})},
		{Path: "BDMV/CLIPINF/00000.clpi", Data: buildCLPI(45000, 90000, true)},
		{Path: "BDMV/CLIPINF/00001.clpi", Data: buildCLPI(45000, 135000, true)},
		{Path: "BDMV/CLIPINF/00002.clpi", Data: buildCLPI(45000, 90000, false)},
		{Path: "BDMV/STREAM/00000.m2ts", Data: buildM2TS(menuES, buildTopMenuIGSegments(), 90000)},
		{Path: "BDMV/STREAM/00001.m2ts", Data: buildM2TS(featES, buildPopupMenuIGSegments(), 90000)},
		{Path: "BDMV/STREAM/00002.m2ts", Data: buildM2TS(bonusES, nil, 90000)},
		{Path: "BDMV/AUXDATA/sound.bdmv", Data: buildSoundBDMV()},
	}

	// Write unpacked BDMV/ tree.
	if err := os.RemoveAll(filepath.Join(*outDir, "BDMV")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, f := range files {
		dst := filepath.Join(*outDir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := os.WriteFile(dst, f.Data, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	// Write ISO 9660 image readable by internal/iso.Analyze.
	isoBytes := isotest.Build("ETHER_HDMV_FIXTURE", files)
	if err := os.WriteFile(filepath.Join(*outDir, "fixture.iso"), isoBytes, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// --- 1. BDMV/index.bdmv (INDX0200) ---

func buildIndexBDMV() []byte {
	// Header: 40 bytes
	// AppInfoBDMV at offset 40: 4-byte length (34) + 34 bytes = 38 bytes (ends at offset 78)
	// Indexes at offset 78.
	const indexesStart = 78

	var buf bytes.Buffer
	// Header (40 bytes)
	buf.WriteString("INDX0200")
	writeU32(&buf, indexesStart) // indexes_start_address
	writeU32(&buf, 0)            // extension_data_start_address
	buf.Write(make([]byte, 24))  // reserved

	// AppInfoBDMV (38 bytes)
	writeU32(&buf, 34)
	// Byte 0: reserved(1)=0, initial_output_mode_preference(1)=0 (2D), SS_content_exist(1)=0, reserved(1)=0, initial_dynamic_range(4)=0
	buf.WriteByte(0x00)
	// Byte 1: video_format(4)=6 (1080p), frame_rate(4)=1 (23.976fps)
	buf.WriteByte((6 << 4) | 1)
	// 32 bytes provider user_data
	userData := make([]byte, 32)
	copy(userData, "ETHER-HDMV-FIXTURE")
	buf.Write(userData)

	// Indexes block
	var idx bytes.Buffer
	// FirstPlayback: HDMV interactive -> MovieObject 0
	writeIndexPlaybackObj(&idx, 1, 0, 1, 0)
	// TopMenu: HDMV interactive -> MovieObject 0
	writeIndexPlaybackObj(&idx, 1, 0, 1, 0)
	// num_titles = 2
	writeU16(&idx, 2)
	// Title 1: HDMV movie (access=permitted=0) -> MovieObject 1
	writeIndexPlaybackObj(&idx, 1, 0, 0, 1)
	// Title 2: HDMV movie (access=permitted=0) -> MovieObject 2
	writeIndexPlaybackObj(&idx, 1, 0, 0, 2)

	writeU32(&buf, uint32(idx.Len()))
	buf.Write(idx.Bytes())
	return buf.Bytes()
}

func writeIndexPlaybackObj(w *bytes.Buffer, objType, accessType, playbackType byte, mobjID uint16) {
	// 4 bytes: object_type(2) | access_type(2) | reserved(28)
	writeU32(w, (uint32(objType&3)<<30)|(uint32(accessType&3)<<28))
	// 8 bytes HDMV ref: playback_type(2) | reserved(14) | id_ref(16) | reserved(32)
	writeU16(w, uint16(playbackType&3)<<14)
	writeU16(w, mobjID)
	writeU32(w, 0)
}

// --- 2. BDMV/MovieObject.bdmv (MOBJ0200) ---

type mobjCmd [12]byte

// encodeCmd builds a 12-byte HDMV navigation command matching libbluray's mobj_parse_cmd.
func encodeCmd(opCnt, grp, subGrp uint8, imm1, imm2 bool, branchOpt, cmpOpt, setOpt uint8, dst, src uint32) mobjCmd {
	var c mobjCmd
	c[0] = ((opCnt & 0x07) << 5) | ((grp & 0x03) << 3) | (subGrp & 0x07)
	var b1 uint8
	if imm1 {
		b1 |= 0x80
	}
	if imm2 {
		b1 |= 0x40
	}
	b1 |= branchOpt & 0x0f
	c[1] = b1
	c[2] = cmpOpt & 0x0f
	c[3] = setOpt & 0x1f
	binary.BigEndian.PutUint32(c[4:8], dst)
	binary.BigEndian.PutUint32(c[8:12], src)
	return c
}

func cmdPlayPL(pl uint32) mobjCmd {
	// grp=0 (BRANCH), subGrp=2 (PLAY), branchOpt=0 (PLAY_PL), opCnt=1, imm1=true
	return encodeCmd(1, 0, 2, true, false, 0, 0, 0, pl, 0)
}

func cmdJumpTitle(title uint32) mobjCmd {
	// grp=0 (BRANCH), subGrp=1 (JUMP), branchOpt=1 (JUMP_TITLE), opCnt=1, imm1=true
	return encodeCmd(1, 0, 1, true, false, 1, 0, 0, title, 0)
}

func cmdSetButtonPage(page uint8, button uint16) mobjCmd {
	// grp=2 (SET), subGrp=1 (SETSYSTEM), setOpt=3 (SET_BUTTON_PAGE), opCnt=2, imm1=true, imm2=true
	// dst: bit31=1 (set button) | buttonID; src: bit31=1 (set page) | pageID
	return encodeCmd(2, 2, 1, true, true, 0, 0, 3, 0x80000000|uint32(button), 0x80000000|uint32(page))
}

func cmdPopupOff() mobjCmd {
	// grp=2 (SET), subGrp=1 (SETSYSTEM), setOpt=7 (POPUP_OFF), opCnt=0
	return encodeCmd(0, 2, 1, false, false, 0, 0, 7, 0, 0)
}

func buildMovieObjectBDMV() []byte {
	type movieObj struct {
		resumeIntention bool
		cmds            []mobjCmd
	}
	objs := []movieObj{
		// Object 0: FirstPlay & TopMenu -> PlayPL 0 (menu), then JumpTitle 0 (loop)
		{resumeIntention: false, cmds: []mobjCmd{cmdPlayPL(0), cmdJumpTitle(0)}},
		// Object 1: Title 1 (Main Feature) -> PlayPL 1, then JumpTitle 0 (TopMenu)
		{resumeIntention: true, cmds: []mobjCmd{cmdPlayPL(1), cmdJumpTitle(0)}},
		// Object 2: Title 2 (Bonus Clip) -> PlayPL 2, then JumpTitle 0 (TopMenu)
		{resumeIntention: true, cmds: []mobjCmd{cmdPlayPL(2), cmdJumpTitle(0)}},
	}

	var body bytes.Buffer
	writeU32(&body, 0) // reserved
	writeU16(&body, uint16(len(objs)))
	for _, o := range objs {
		var flags uint16
		if o.resumeIntention {
			flags |= 1 << 15
		}
		writeU16(&body, flags)
		writeU16(&body, uint16(len(o.cmds)))
		for _, cmd := range o.cmds {
			body.Write(cmd[:])
		}
	}

	var buf bytes.Buffer
	buf.WriteString("MOBJ0200")
	writeU32(&buf, 0)           // extension_data_start_address
	buf.Write(make([]byte, 28)) // reserved (header total = 40 bytes)
	writeU32(&buf, uint32(body.Len()))
	buf.Write(body.Bytes())
	return buf.Bytes()
}

// --- 3. BDMV/PLAYLIST/NNNNN.mpls (MPLS0200 with full STN table + PlayListMarks) ---

func buildMPLS(clip string, inTime, outTime uint32, hasIG bool, stillMode byte, marks []uint32) []byte {
	// AppInfoPlayList at offset 40: 4-byte length (14) + 14 bytes = 18 bytes (ends at offset 58)
	var appInfo bytes.Buffer
	writeU32(&appInfo, 14)
	appInfo.WriteByte(0)           // reserved
	appInfo.WriteByte(1)           // playback_type = 1 (standard sequential)
	writeU16(&appInfo, 0)          // reserved
	appInfo.Write(make([]byte, 8)) // UO_mask_table
	writeU16(&appInfo, 0)          // flags

	// STN table
	var stnBody bytes.Buffer
	writeU16(&stnBody, 0) // reserved
	stnBody.WriteByte(1)  // num_video
	stnBody.WriteByte(0)  // num_audio
	stnBody.WriteByte(0)  // num_pg
	if hasIG {
		stnBody.WriteByte(1) // num_ig
	} else {
		stnBody.WriteByte(0)
	}
	stnBody.WriteByte(0)           // num_secondary_audio
	stnBody.WriteByte(0)           // num_secondary_video
	stnBody.WriteByte(0)           // num_pip_pg
	stnBody.WriteByte(0)           // num_dv
	stnBody.Write(make([]byte, 4)) // reserved

	// Video stream entry: len=9, type=1 (PlayItem), pid=0x1011, pad 6 bytes
	stnBody.Write([]byte{9, 1, 0x10, 0x11, 0, 0, 0, 0, 0, 0})
	// Video stream attributes: len=5, coding=0x1B (H.264), format=6 (1080p) | rate=1 (23.976), pad 3
	stnBody.Write([]byte{5, 0x1B, (6 << 4) | 1, 0, 0, 0})

	if hasIG {
		// IG stream entry: len=9, type=1 (PlayItem), pid=0x1400, pad 6 bytes
		stnBody.Write([]byte{9, 1, 0x14, 0x00, 0, 0, 0, 0, 0, 0})
		// IG stream attributes: len=5, coding=0x91 (IG), lang="eng", pad 1
		stnBody.Write([]byte{5, 0x91, 'e', 'n', 'g', 0})
	}

	// PlayItem body
	var pi bytes.Buffer
	pi.WriteString(clip) // 5 bytes clip_id
	pi.WriteString("M2TS")
	writeU16(&pi, 0x0001) // reserved(11)=0, is_multi_angle(1)=0, connection_condition(4)=1
	pi.WriteByte(0)       // ref_to_STC_id
	writeU32(&pi, inTime)
	writeU32(&pi, outTime)
	pi.Write(make([]byte, 8)) // UO_mask_table
	pi.WriteByte(0)           // random_access_flag(1) + reserved(7)
	pi.WriteByte(stillMode)   // 0=none, 2=infinite still
	writeU16(&pi, 0)          // still_time
	writeU16(&pi, uint16(stnBody.Len()))
	pi.Write(stnBody.Bytes())

	// PlayList block
	var pl bytes.Buffer
	writeU16(&pl, 0) // reserved
	writeU16(&pl, 1) // number_of_PlayItems
	writeU16(&pl, 0) // number_of_SubPaths
	writeU16(&pl, uint16(pi.Len()))
	pl.Write(pi.Bytes())

	// PlayListMark block
	var plm bytes.Buffer
	writeU16(&plm, uint16(len(marks)))
	for _, m := range marks {
		plm.WriteByte(0)       // reserved
		plm.WriteByte(1)       // mark_type = 1 (entry mark / chapter)
		writeU16(&plm, 0)      // ref_to_PlayItem_id
		writeU32(&plm, m)      // mark_time_stamp (45 kHz)
		writeU16(&plm, 0xFFFF) // entry_ES_PID
		writeU32(&plm, 0)      // duration
	}

	playListStart := uint32(40 + appInfo.Len())
	playMarkStart := playListStart + 4 + uint32(pl.Len())

	var buf bytes.Buffer
	buf.WriteString("MPLS0200")
	writeU32(&buf, playListStart)
	writeU32(&buf, playMarkStart)
	writeU32(&buf, 0)           // extension_data_start_address
	buf.Write(make([]byte, 20)) // reserved (header total = 40 bytes)
	buf.Write(appInfo.Bytes())
	writeU32(&buf, uint32(pl.Len()))
	buf.Write(pl.Bytes())
	writeU32(&buf, uint32(plm.Len()))
	buf.Write(plm.Bytes())
	return buf.Bytes()
}

// --- 4. BDMV/CLIPINF/NNNNN.clpi (HDMV0200 minimal ClipInfo) ---

func buildCLPI(inTime, outTime uint32, hasIG bool) []byte {
	// ClipInfo block at offset 40
	var clipInfo bytes.Buffer
	writeU16(&clipInfo, 0)            // reserved
	clipInfo.WriteByte(1)             // clip_stream_type = 1 (AV stream)
	clipInfo.WriteByte(1)             // application_type = 1 (Main TS for Movie)
	writeU32(&clipInfo, 0)            // is_ATC_delta=0
	writeU32(&clipInfo, 1000000)      // ts_recording_rate
	writeU32(&clipInfo, 1)            // num_source_packets
	clipInfo.Write(make([]byte, 128)) // reserved
	// TS_type_info_block (32 bytes: length=30 + validity=0x80 + "HDMV" + 25 zero bytes)
	writeU16(&clipInfo, 30)
	clipInfo.WriteByte(0x80)
	clipInfo.WriteString("HDMV")
	clipInfo.Write(make([]byte, 25))

	// SequenceInfo block (1 ATC sequence, 1 STC sequence)
	var seqInfo bytes.Buffer
	seqInfo.WriteByte(0)       // reserved
	seqInfo.WriteByte(1)       // num_atc_seq
	writeU32(&seqInfo, 0)      // spn_atc_start
	seqInfo.WriteByte(1)       // num_stc_seq
	seqInfo.WriteByte(0)       // offset_stc_id
	writeU16(&seqInfo, 0x1001) // pcr_pid
	writeU32(&seqInfo, 0)      // spn_stc_start
	writeU32(&seqInfo, inTime)
	writeU32(&seqInfo, outTime)

	// ProgramInfo block (1 program with video 0x1011 and optional IG 0x1400)
	var progInfo bytes.Buffer
	progInfo.WriteByte(0)       // reserved
	progInfo.WriteByte(1)       // num_prog
	writeU32(&progInfo, 0)      // spn_program_sequence_start
	writeU16(&progInfo, 0x0100) // program_map_pid
	numStreams := byte(1)
	if hasIG {
		numStreams = 2
	}
	progInfo.WriteByte(numStreams)
	progInfo.WriteByte(0) // num_groups
	// Stream 1: H.264 0x1011
	writeU16(&progInfo, 0x1011)
	progInfo.Write([]byte{21, 0x1B, (6 << 4) | 1, 0x03, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	if hasIG {
		writeU16(&progInfo, 0x1400)
		progInfo.Write([]byte{21, 0x91, 'e', 'n', 'g', 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	}

	// CPI block (empty)
	var cpi bytes.Buffer
	writeU16(&cpi, 0)

	seqStart := uint32(40 + 4 + clipInfo.Len())
	progStart := seqStart + 4 + uint32(seqInfo.Len())
	cpiStart := progStart + 4 + uint32(progInfo.Len())

	var buf bytes.Buffer
	buf.WriteString("HDMV0200")
	writeU32(&buf, seqStart)
	writeU32(&buf, progStart)
	writeU32(&buf, cpiStart)
	writeU32(&buf, 0)           // clip_mark_start
	writeU32(&buf, 0)           // ext_data_start
	buf.Write(make([]byte, 12)) // reserved (header = 40 bytes)
	writeU32(&buf, uint32(clipInfo.Len()))
	buf.Write(clipInfo.Bytes())
	writeU32(&buf, uint32(seqInfo.Len()))
	buf.Write(seqInfo.Bytes())
	writeU32(&buf, uint32(progInfo.Len()))
	buf.Write(progInfo.Bytes())
	writeU32(&buf, uint32(cpi.Len()))
	buf.Write(cpi.Bytes())
	return buf.Bytes()
}

// --- 5. HDMV Interactive Graphics Segments (ICS 0x18, PDS 0x14, ODS 0x15, END 0x80) ---

type igSegment struct {
	segType byte
	payload []byte
}

type igButtonSpec struct {
	id          uint16
	numSelect   uint16
	autoAction  bool
	x, y        uint16
	up, down    uint16
	left, right uint16
	normObj     uint16
	selSound    uint8
	selObj      uint16
	actSound    uint8
	actObj      uint16
	cmds        []mobjCmd
}

type igPageSpec struct {
	id         uint8
	defaultSel uint16
	paletteID  uint8
	buttons    []igButtonSpec
}

func buildICS(uiModel uint8, pages []igPageSpec) igSegment {
	var ic bytes.Buffer
	// stream_model(1)=0 (muxed), ui_model(1)=uiModel, reserved(6)=0
	ic.WriteByte((uiModel & 1) << 6)
	// stream_model == 0 -> composition_timeout_pts (40 bits) + selection_timeout_pts (40 bits)
	ic.Write(make([]byte, 5)) // composition_timeout_pts = 0 (no timeout)
	ic.Write(make([]byte, 5)) // selection_timeout_pts = 0 (no timeout)
	// user_timeout_duration (24 bits) = 0
	ic.Write([]byte{0, 0, 0})
	// num_pages
	ic.WriteByte(uint8(len(pages)))
	for _, pg := range pages {
		ic.WriteByte(pg.id)
		ic.WriteByte(0)           // version
		ic.Write(make([]byte, 8)) // uo_mask_table
		// in_effects: num_windows=0, num_effects=0
		ic.Write([]byte{0, 0})
		// out_effects: num_windows=0, num_effects=0
		ic.Write([]byte{0, 0})
		ic.WriteByte(1) // animation_frame_rate_code
		writeU16(&ic, pg.defaultSel)
		writeU16(&ic, 0xFFFF) // default_activated_button_id_ref (none)
		ic.WriteByte(pg.paletteID)
		// 1 BOG per button so all buttons are simultaneously visible.
		ic.WriteByte(uint8(len(pg.buttons)))
		for _, b := range pg.buttons {
			writeU16(&ic, b.id) // default_valid_button_id_ref
			ic.WriteByte(1)     // num_buttons in BOG
			writeU16(&ic, b.id)
			writeU16(&ic, b.numSelect)
			if b.autoAction {
				ic.WriteByte(0x80)
			} else {
				ic.WriteByte(0x00)
			}
			writeU16(&ic, b.x)
			writeU16(&ic, b.y)
			writeU16(&ic, b.up)
			writeU16(&ic, b.down)
			writeU16(&ic, b.left)
			writeU16(&ic, b.right)
			writeU16(&ic, b.normObj)
			writeU16(&ic, b.normObj)
			ic.WriteByte(0x00) // normal_repeat_flag
			ic.WriteByte(b.selSound)
			writeU16(&ic, b.selObj)
			writeU16(&ic, b.selObj)
			ic.WriteByte(0x00) // selected_repeat_flag
			ic.WriteByte(b.actSound)
			writeU16(&ic, b.actObj)
			writeU16(&ic, b.actObj)
			writeU16(&ic, uint16(len(b.cmds)))
			for _, cmd := range b.cmds {
				ic.Write(cmd[:])
			}
		}
	}

	var seg bytes.Buffer
	// video_descriptor: 1920x1080, frame_rate=1 (23.976)
	writeU16(&seg, 1920)
	writeU16(&seg, 1080)
	seg.WriteByte(1 << 4)
	// composition_descriptor: number=0, state=2 (epoch_start = 0b10 << 6 = 0x80)
	writeU16(&seg, 0)
	seg.WriteByte(0x80)
	// sequence_descriptor: first_in_seq=1, last_in_seq=1 (0xC0)
	seg.WriteByte(0xC0)
	// interactive_composition_data_length (24-bit BE)
	icLen := ic.Len()
	seg.Write([]byte{byte(icLen >> 16), byte(icLen >> 8), byte(icLen)})
	seg.Write(ic.Bytes())

	return igSegment{segType: 0x18, payload: seg.Bytes()}
}

func buildPDS(paletteID uint8) igSegment {
	var p bytes.Buffer
	p.WriteByte(paletteID)
	p.WriteByte(0) // version
	// Entries: id, Y, Cr, Cb, Alpha (BT.709 YCrCb)
	entries := [][5]byte{
		{0, 16, 128, 128, 0},    // transparent
		{1, 45, 110, 185, 230},  // deep navy fill (normal)
		{2, 180, 85, 165, 255},  // bright cyan fill (selected)
		{3, 170, 75, 95, 255},   // bright green fill (activated)
		{4, 235, 128, 128, 255}, // white border/accent
		{5, 175, 170, 65, 255},  // warm amber fill (submenu button)
	}
	for _, e := range entries {
		p.Write(e[:])
	}
	return igSegment{segType: 0x14, payload: p.Bytes()}
}

// buildODS encodes a bordered rectangle with a distinct horizontal stripe pattern using BD RLE.
func buildODS(id, w, h uint16, borderColor, fillColor, accentColor byte) igSegment {
	var rle bytes.Buffer
	writeRun := func(color byte, count int) {
		for count > 0 {
			n := count
			if n > 16383 {
				n = 16383
			}
			if color == 0 {
				if n <= 63 {
					rle.Write([]byte{0x00, byte(n)})
				} else {
					rle.Write([]byte{0x00, 0x40 | byte(n>>8), byte(n)})
				}
			} else if n == 1 {
				rle.WriteByte(color)
			} else if n <= 63 {
				rle.Write([]byte{0x00, 0x80 | byte(n), color})
			} else {
				rle.Write([]byte{0x00, 0xC0 | byte(n>>8), byte(n), color})
			}
			count -= n
		}
	}

	const border = 4
	for y := 0; y < int(h); y++ {
		if y < border || y >= int(h)-border {
			writeRun(borderColor, int(w))
		} else if y >= int(h)/2-4 && y < int(h)/2+4 {
			// Inner accent bar makes each button/state clearly identifiable.
			writeRun(borderColor, border)
			writeRun(fillColor, 16)
			writeRun(accentColor, int(w)-2*border-32)
			writeRun(fillColor, 16)
			writeRun(borderColor, border)
		} else {
			writeRun(borderColor, border)
			writeRun(fillColor, int(w)-2*border)
			writeRun(borderColor, border)
		}
		// End-of-line marker in BD RLE: 0x00 0x00
		rle.Write([]byte{0x00, 0x00})
	}

	var obj bytes.Buffer
	writeU16(&obj, id)
	obj.WriteByte(0)    // version
	obj.WriteByte(0xC0) // first_in_seq | last_in_seq
	dataLen := 4 + rle.Len()
	obj.Write([]byte{byte(dataLen >> 16), byte(dataLen >> 8), byte(dataLen)})
	writeU16(&obj, w)
	writeU16(&obj, h)
	obj.Write(rle.Bytes())

	return igSegment{segType: 0x15, payload: obj.Bytes()}
}

func buildTopMenuIGSegments() []igSegment {
	pages := []igPageSpec{
		{
			id:         0,
			defaultSel: 1,
			paletteID:  0,
			buttons: []igButtonSpec{
				{
					id: 1, numSelect: 1, x: 160, y: 720,
					up: 2, down: 2, left: 1, right: 1,
					normObj: 0, selSound: 0, selObj: 1, actSound: 1, actObj: 2,
					cmds: []mobjCmd{cmdJumpTitle(1)},
				},
				{
					id: 2, numSelect: 2, x: 160, y: 820,
					up: 1, down: 1, left: 2, right: 2,
					normObj: 3, selSound: 0, selObj: 4, actSound: 1, actObj: 5,
					cmds: []mobjCmd{cmdSetButtonPage(1, 1)},
				},
			},
		},
		{
			id:         1,
			defaultSel: 1,
			paletteID:  0,
			buttons: []igButtonSpec{
				{
					id: 1, numSelect: 1, x: 160, y: 720,
					up: 2, down: 2, left: 1, right: 1,
					normObj: 0, selSound: 0, selObj: 1, actSound: 1, actObj: 2,
					cmds: []mobjCmd{cmdJumpTitle(2)},
				},
				{
					id: 2, numSelect: 2, x: 160, y: 820,
					up: 1, down: 1, left: 2, right: 2,
					normObj: 3, selSound: 0, selObj: 4, actSound: 1, actObj: 5,
					cmds: []mobjCmd{cmdSetButtonPage(0, 1)},
				},
			},
		},
	}

	return []igSegment{
		buildICS(0, pages), // ui_model=0: always-on Top Menu
		buildPDS(0),
		buildODS(0, 280, 72, 4, 1, 4), // Btn 1 normal (navy + white bar)
		buildODS(1, 280, 72, 4, 2, 4), // Btn 1 selected (cyan + white bar)
		buildODS(2, 280, 72, 4, 3, 4), // Btn 1 activated (green + white bar)
		buildODS(3, 280, 72, 4, 1, 5), // Btn 2 normal (navy + amber bar)
		buildODS(4, 280, 72, 4, 5, 4), // Btn 2 selected (amber + white bar)
		buildODS(5, 280, 72, 4, 3, 4), // Btn 2 activated (green + white bar)
		{segType: 0x80, payload: nil}, // END
	}
}

func buildPopupMenuIGSegments() []igSegment {
	pages := []igPageSpec{
		{
			id:         0,
			defaultSel: 1,
			paletteID:  0,
			buttons: []igButtonSpec{
				{
					id: 1, numSelect: 1, x: 120, y: 900,
					up: 1, down: 1, left: 2, right: 2,
					normObj: 0, selSound: 0, selObj: 1, actSound: 1, actObj: 2,
					cmds: []mobjCmd{cmdPopupOff()},
				},
				{
					id: 2, numSelect: 2, x: 400, y: 900,
					up: 2, down: 2, left: 1, right: 1,
					normObj: 3, selSound: 0, selObj: 4, actSound: 1, actObj: 5,
					cmds: []mobjCmd{cmdJumpTitle(0)},
				},
			},
		},
	}

	return []igSegment{
		buildICS(1, pages), // ui_model=1: Popup Menu overlay
		buildPDS(0),
		buildODS(0, 240, 64, 4, 1, 4),
		buildODS(1, 240, 64, 4, 2, 4),
		buildODS(2, 240, 64, 4, 3, 4),
		buildODS(3, 240, 64, 4, 1, 5),
		buildODS(4, 240, 64, 4, 5, 4),
		buildODS(5, 240, 64, 4, 3, 4),
		{segType: 0x80, payload: nil}, // END
	}
}

// --- 6. Minimal 192-byte BDAV M2TS muxer (PAT, PMT, H.264 0x1011, IG 0x1400) ---

func buildM2TS(h264ES []byte, igSegs []igSegment, pts90k uint64) []byte {
	var out bytes.Buffer
	cc := map[uint16]byte{}
	ats := uint32(0)

	emitTS := func(pid uint16, pusi bool, payload []byte) {
		var pkt [192]byte
		binary.BigEndian.PutUint32(pkt[0:4], ats&0x3FFFFFFF)
		ats += 1000
		pkt[4] = 0x47
		pkt[5] = byte((pid >> 8) & 0x1F)
		if pusi {
			pkt[5] |= 0x40
		}
		pkt[6] = byte(pid & 0xFF)
		c := cc[pid] & 0x0F
		cc[pid] = (c + 1) & 0x0F

		if len(payload) == 184 {
			pkt[7] = 0x10 | c // payload only
			copy(pkt[8:], payload)
		} else {
			// adaptation field stuffing to fill remaining bytes
			stuff := 184 - len(payload)
			pkt[7] = 0x30 | c // adaptation + payload
			pkt[8] = byte(stuff - 1)
			if stuff > 1 {
				pkt[9] = 0x00 // adaptation flags
				for i := 10; i < 8+stuff; i++ {
					pkt[i] = 0xFF
				}
			}
			copy(pkt[8+stuff:], payload)
		}
		out.Write(pkt[:])
	}

	emitPSI := func(pid uint16, section []byte) {
		var p bytes.Buffer
		p.WriteByte(0x00) // pointer_field
		p.Write(section)
		for p.Len() < 184 {
			p.WriteByte(0xFF)
		}
		emitTS(pid, true, p.Bytes()[:184])
	}

	emitPES := func(pid uint16, pes []byte) {
		first := true
		for len(pes) > 0 {
			n := 184
			if len(pes) < n {
				n = len(pes)
			}
			emitTS(pid, first, pes[:n])
			pes = pes[n:]
			first = false
		}
	}

	// PAT (PID 0x0000): Program 1 -> PMT PID 0x0100
	emitPSI(0x0000, buildPATSection(0x0100))
	// PMT (PID 0x0100): HDMV registration + H.264 0x1011 + optional IG 0x1400
	emitPSI(0x0100, buildPMTSection(0x1011, len(igSegs) > 0))

	// H.264 video PES on PID 0x1011 (stream_id 0xE0, unbounded PES length = 0 for video)
	var vpes bytes.Buffer
	vpes.Write([]byte{0x00, 0x00, 0x01, 0xE0, 0x00, 0x00, 0x80, 0x80, 0x05})
	vpes.Write(encodePTS(pts90k))
	vpes.Write(h264ES)
	emitPES(0x1011, vpes.Bytes())

	// IG segments on PID 0x1400 (stream_id 0xBD, one PES packet per segment)
	for _, seg := range igSegs {
		segLen := 3 + len(seg.payload)
		pesLen := 3 + 5 + segLen
		var ipes bytes.Buffer
		ipes.Write([]byte{0x00, 0x00, 0x01, 0xBD})
		writeU16(&ipes, uint16(pesLen))
		ipes.Write([]byte{0x80, 0x80, 0x05})
		ipes.Write(encodePTS(pts90k))
		ipes.WriteByte(seg.segType)
		writeU16(&ipes, uint16(len(seg.payload)))
		ipes.Write(seg.payload)
		emitPES(0x1400, ipes.Bytes())
	}

	return out.Bytes()
}

func encodePTS(pts uint64) []byte {
	return []byte{
		byte(0x21 | (((pts >> 30) & 0x07) << 1)),
		byte((pts >> 22) & 0xFF),
		byte(0x01 | (((pts >> 15) & 0x7F) << 1)),
		byte((pts >> 7) & 0xFF),
		byte(0x01 | ((pts & 0x7F) << 1)),
	}
}

func buildPATSection(pmtPID uint16) []byte {
	var s bytes.Buffer
	s.WriteByte(0x00) // table_id = PAT
	// section_syntax_indicator=1, section_length=13 (5 hdr + 4 entry + 4 CRC)
	writeU16(&s, 0xB000|13)
	writeU16(&s, 0x0001) // transport_stream_id
	s.WriteByte(0xC1)    // version=0, current_next=1
	s.WriteByte(0x00)    // section_number
	s.WriteByte(0x00)    // last_section_number
	writeU16(&s, 0x0001) // program_number = 1
	writeU16(&s, 0xE000|(pmtPID&0x1FFF))
	crc := mpegCRC32(s.Bytes())
	writeU32(&s, crc)
	return s.Bytes()
}

func buildPMTSection(pcrPID uint16, hasIG bool) []byte {
	var body bytes.Buffer
	writeU16(&body, 0x0001) // program_number = 1
	body.WriteByte(0xC1)    // version=0, current_next=1
	body.WriteByte(0x00)    // section_number
	body.WriteByte(0x00)    // last_section_number
	writeU16(&body, 0xE000|(pcrPID&0x1FFF))
	// program_info: registration descriptor "HDMV" (6 bytes)
	progDesc := []byte{0x05, 0x04, 'H', 'D', 'M', 'V'}
	writeU16(&body, 0xF000|uint16(len(progDesc)))
	body.Write(progDesc)
	// ES 1: H.264 (0x1B) on PID 0x1011
	body.WriteByte(0x1B)
	writeU16(&body, 0xE000|0x1011)
	writeU16(&body, 0xF000)
	// ES 2: HDMV IG (0x91) on PID 0x1400
	if hasIG {
		body.WriteByte(0x91)
		writeU16(&body, 0xE000|0x1400)
		writeU16(&body, 0xF000)
	}

	var s bytes.Buffer
	s.WriteByte(0x02) // table_id = PMT
	writeU16(&s, 0xB000|uint16(body.Len()+4))
	s.Write(body.Bytes())
	writeU32(&s, mpegCRC32(s.Bytes()))
	return s.Bytes()
}

func mpegCRC32(data []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// --- 7. BDMV/AUXDATA/sound.bdmv (BCLK0100: 2 synthetic 48 kHz 16-bit mono LPCM clips) ---

func buildSoundBDMV() []byte {
	makeSine := func(freqHz float64, durMs int) []byte {
		n := 48000 * durMs / 1000
		b := make([]byte, n*2)
		for i := 0; i < n; i++ {
			env := 1.0 - float64(i)/float64(n)
			v := int16(12000 * env * math.Sin(2*math.Pi*freqHz*float64(i)/48000.0))
			binary.BigEndian.PutUint16(b[i*2:i*2+2], uint16(v))
		}
		return b
	}

	pcm0 := makeSine(880, 20)  // 20 ms select click (1920 bytes)
	pcm1 := makeSine(1320, 40) // 40 ms activate chime (3840 bytes)
	sounds := [][]byte{pcm0, pcm1}

	// SoundIndex block starts at offset 40:
	//   length (4) + reserved (1) + num_sounds (1) + N * 10 bytes
	// SoundData block starts right after SoundIndex.
	var idx bytes.Buffer
	idx.WriteByte(0) // reserved
	idx.WriteByte(uint8(len(sounds)))
	offset := uint32(0)
	for _, pcm := range sounds {
		// channel_config(4)=1 (mono), sample_rate(4)=1 (48kHz)
		idx.WriteByte((1 << 4) | 1)
		// bits_per_sample(2)=1 (16-bit), reserved(6)=0
		idx.WriteByte(1 << 6)
		writeU32(&idx, offset)
		writeU32(&idx, uint32(len(pcm)))
		offset += uint32(len(pcm))
	}

	// data_start points directly to PCM sample data (after the 4-byte SoundData length if present,
	// matching libbluray sound_parse.c: bs_seek_byte(bs, data_start + data_offsets[i])).
	soundDataStart := uint32(40 + 4 + idx.Len())

	var buf bytes.Buffer
	buf.WriteString("BCLK0100")
	writeU32(&buf, soundDataStart) // sound_data_start_address
	writeU32(&buf, 0)              // extension_data_start_address
	buf.Write(make([]byte, 24))    // reserved (header = 40 bytes)
	writeU32(&buf, uint32(idx.Len()))
	buf.Write(idx.Bytes())
	for _, pcm := range sounds {
		buf.Write(pcm)
	}
	return buf.Bytes()
}

func writeU16(w *bytes.Buffer, v uint16) {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	w.Write(b[:])
}

func writeU32(w *bytes.Buffer, v uint32) {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	w.Write(b[:])
}
