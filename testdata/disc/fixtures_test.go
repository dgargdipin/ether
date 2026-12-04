package disc_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/iso"
)

func TestDVDFixture(t *testing.T) {
	isoPath := filepath.Join("dvd", "fixture.iso")
	f, err := os.Open(isoPath)
	if err != nil {
		t.Fatalf("open %s: %v", isoPath, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		t.Fatalf("stat %s: %v", isoPath, err)
	}
	if fi.Size() > 2<<20 {
		t.Fatalf("dvd fixture.iso too large: %d bytes", fi.Size())
	}

	an, err := iso.Analyze(context.Background(), f, fi.Size(), nil)
	if err != nil {
		t.Fatalf("iso.Analyze(%s): %v", isoPath, err)
	}
	if an.Label != "ETHER_DVD_FIXTURE" {
		t.Fatalf("label = %q, want ETHER_DVD_FIXTURE", an.Label)
	}

	wantFiles := []string{
		"VIDEO_TS/VIDEO_TS.BUP",
		"VIDEO_TS/VIDEO_TS.IFO",
		"VIDEO_TS/VIDEO_TS.VOB",
		"VIDEO_TS/VTS_01_0.BUP",
		"VIDEO_TS/VTS_01_0.IFO",
		"VIDEO_TS/VTS_01_0.VOB",
		"VIDEO_TS/VTS_01_1.VOB",
	}
	byPath := map[string][]byte{}
	for _, entry := range an.Files {
		buf := make([]byte, entry.Size)
		var pos int64
		for _, ext := range entry.Extents {
			if _, err := f.ReadAt(buf[pos:pos+ext.Length], ext.Offset); err != nil {
				t.Fatalf("read extent %s: %v", entry.Path, err)
			}
			pos += ext.Length
		}
		byPath[strings.ToUpper(entry.Path)] = buf
	}
	for _, wp := range wantFiles {
		got, ok := byPath[wp]
		if !ok {
			t.Fatalf("missing %s in fixture.iso", wp)
		}
		diskBytes, err := os.ReadFile(filepath.Join("dvd", filepath.FromSlash(wp)))
		if err != nil {
			t.Fatalf("read folder %s: %v", wp, err)
		}
		if !bytes.Equal(got, diskBytes) {
			t.Fatalf("%s differs between fixture.iso and VIDEO_TS/", wp)
		}
	}

	if got := string(byPath["VIDEO_TS/VIDEO_TS.IFO"][:12]); got != "DVDVIDEO-VMG" {
		t.Fatalf("VIDEO_TS.IFO magic = %q, want DVDVIDEO-VMG", got)
	}
	if got := string(byPath["VIDEO_TS/VTS_01_0.IFO"][:12]); got != "DVDVIDEO-VTS" {
		t.Fatalf("VTS_01_0.IFO magic = %q, want DVDVIDEO-VTS", got)
	}

	// Verify NAV PCI HLI button counts and SPU substream 0x20 in both menu VOBs.
	checkMenuVOB(t, "VIDEO_TS/VIDEO_TS.VOB", byPath["VIDEO_TS/VIDEO_TS.VOB"], 2)
	checkMenuVOB(t, "VIDEO_TS/VTS_01_0.VOB", byPath["VIDEO_TS/VTS_01_0.VOB"], 3)

	// Verify cell still_time == 0xFF (infinite still) on both VMGM (0xC8) and VTSM (0xD0) menu PGCs.
	checkMenuCellStill(t, "VIDEO_TS.IFO (VMGM)", byPath["VIDEO_TS/VIDEO_TS.IFO"], 0xC8)
	checkMenuCellStill(t, "VTS_01_0.IFO (VTSM)", byPath["VIDEO_TS/VTS_01_0.IFO"], 0xD0)
}

func checkMenuVOB(t *testing.T, name string, vob []byte, wantButtons int) {
	t.Helper()
	if len(vob) == 0 || len(vob)%2048 != 0 {
		t.Fatalf("%s size %d not a non-empty multiple of 2048", name, len(vob))
	}
	var sawHLI, sawSPU bool
	for off := 0; off < len(vob); off += 2048 {
		sec := vob[off : off+2048]
		if !bytes.Equal(sec[0:4], []byte{0x00, 0x00, 0x01, 0xBA}) {
			continue
		}
		// NAV pack: system header at +14 (00 00 01 BB), PCI private_stream_2 at +38 (00 00 01 BF, len=0x03D4, substream=0x00)
		if bytes.Equal(sec[38:42], []byte{0x00, 0x00, 0x01, 0xBF}) && sec[44] == 0x00 {
			pci := sec[45 : 45+979]
			// PCI layout: PCI_GI (60B) + NSLI_GI (36B) = 96B (0x60); HLI_GI starts at 0x60.
			// hli_ss (2B, low 2 bits = status); btn_ns at +0x60+18 (low 6 bits).
			hliSS := binary.BigEndian.Uint16(pci[0x60:0x62]) & 0x03
			if hliSS != 0 {
				btnNS := int(pci[0x60+18] & 0x3F)
				if btnNS != wantButtons {
					t.Fatalf("%s HLI button count = %d, want %d", name, btnNS, wantButtons)
				}
				sawHLI = true
			}
		}
		// SPU packet: private_stream_1 (00 00 01 BD) at +14; substream ID follows PES optional header.
		if bytes.Equal(sec[14:18], []byte{0x00, 0x00, 0x01, 0xBD}) {
			hdrLen := int(sec[22])
			subOff := 23 + hdrLen
			if subOff < 2048 && sec[subOff] == 0x20 {
				sawSPU = true
			}
		}
	}
	if !sawHLI {
		t.Fatalf("%s: no active NAV PCI HLI found", name)
	}
	if !sawSPU {
		t.Fatalf("%s: no SPU substream 0x20 packet found", name)
	}
}

// checkMenuCellStill parses PGCI_UT -> first LU -> first PGC -> C_PBIT cell[0].still_time == 0xFF.
func checkMenuCellStill(t *testing.T, name string, ifo []byte, pgciutSectorOff int) {
	t.Helper()
	sec := binary.BigEndian.Uint32(ifo[pgciutSectorOff : pgciutSectorOff+4])
	if sec == 0 {
		t.Fatalf("%s: PGCI_UT sector is 0", name)
	}
	base := int(sec) * 2048
	// PGCI_UT header: num_LUs(2), reserved(2), end_byte(4), then 8-byte LU entries starting at +8.
	luOff := binary.BigEndian.Uint32(ifo[base+12 : base+16])
	lu := base + int(luOff)
	// LU SRP table: num_PGCs(2), reserved(2), end_byte(4), then 8-byte PGC SRPs at +8 (offset at +12).
	pgcOff := binary.BigEndian.Uint32(ifo[lu+12 : lu+16])
	pgc := lu + int(pgcOff)
	// Cell Playback Info Table offset is at PGC+0xE8 (uint16 BE).
	cpbitOff := binary.BigEndian.Uint16(ifo[pgc+0xE8 : pgc+0xEA])
	if cpbitOff == 0 {
		t.Fatalf("%s: C_PBIT offset is 0", name)
	}
	// Each cell playback entry is 24 bytes; still_time is byte +2 (after 2-byte category).
	stillTime := ifo[pgc+int(cpbitOff)+2]
	if stillTime != 0xFF {
		t.Fatalf("%s: menu cell[0] still_time = 0x%02X, want 0xFF (infinite)", name, stillTime)
	}
}

func TestHDMVFixture(t *testing.T) {
	isoPath := filepath.Join("hdmv", "fixture.iso")
	f, err := os.Open(isoPath)
	if err != nil {
		t.Fatalf("open %s: %v", isoPath, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		t.Fatalf("stat %s: %v", isoPath, err)
	}
	if fi.Size() > 2<<20 {
		t.Fatalf("hdmv fixture.iso too large: %d bytes", fi.Size())
	}

	an, err := iso.Analyze(context.Background(), f, fi.Size(), nil)
	if err != nil {
		t.Fatalf("iso.Analyze(%s): %v", isoPath, err)
	}
	if an.Label != "ETHER_HDMV_FIXTURE" {
		t.Fatalf("label = %q, want ETHER_HDMV_FIXTURE", an.Label)
	}
	if len(an.MainFeature) != 1 || !strings.EqualFold(an.MainFeature[0].Path, "BDMV/STREAM/00001.m2ts") {
		t.Fatalf("MainFeature = %+v, want [BDMV/STREAM/00001.m2ts]", an.MainFeature)
	}
	if an.DurationTicks != 90000 {
		t.Fatalf("MainFeature DurationTicks = %d, want 90000 (2s)", an.DurationTicks)
	}

	byPath := map[string][]byte{}
	for _, entry := range an.Files {
		buf := make([]byte, entry.Size)
		var pos int64
		for _, ext := range entry.Extents {
			if _, err := f.ReadAt(buf[pos:pos+ext.Length], ext.Offset); err != nil {
				t.Fatalf("read extent %s: %v", entry.Path, err)
			}
			pos += ext.Length
		}
		byPath[strings.ToUpper(entry.Path)] = buf
		diskBytes, err := os.ReadFile(filepath.Join("hdmv", filepath.FromSlash(entry.Path)))
		if err != nil {
			t.Fatalf("read folder %s: %v", entry.Path, err)
		}
		if !bytes.Equal(buf, diskBytes) {
			t.Fatalf("%s differs between fixture.iso and BDMV/", entry.Path)
		}
	}

	// Verify index.bdmv (INDX0200)
	indx := byPath["BDMV/INDEX.BDMV"]
	if string(indx[:8]) != "INDX0200" {
		t.Fatalf("index.bdmv magic = %q", indx[:8])
	}
	idxStart := binary.BigEndian.Uint32(indx[8:12])
	idxLen := binary.BigEndian.Uint32(indx[idxStart : idxStart+4])
	if int(idxStart)+4+int(idxLen) != len(indx) {
		t.Fatalf("index.bdmv length mismatch: start=%d len=%d file=%d", idxStart, idxLen, len(indx))
	}
	numTitles := binary.BigEndian.Uint16(indx[idxStart+4+24 : idxStart+4+26])
	if numTitles != 2 {
		t.Fatalf("index.bdmv num_titles = %d, want 2", numTitles)
	}

	// Verify MovieObject.bdmv (MOBJ0200)
	mobj := byPath["BDMV/MOVIEOBJECT.BDMV"]
	if string(mobj[:8]) != "MOBJ0200" {
		t.Fatalf("MovieObject.bdmv magic = %q", mobj[:8])
	}
	numObjs := binary.BigEndian.Uint16(mobj[48:50])
	if numObjs != 3 {
		t.Fatalf("MovieObject.bdmv num_objects = %d, want 3", numObjs)
	}

	// Verify MPLS playlists parse via internal/iso.ParseMPLS.
	for _, tc := range []struct {
		path string
		clip string
		dur  int64
	}{
		{"BDMV/PLAYLIST/00000.MPLS", "00000", 45000},
		{"BDMV/PLAYLIST/00001.MPLS", "00001", 90000},
		{"BDMV/PLAYLIST/00002.MPLS", "00002", 45000},
	} {
		pl, err := iso.ParseMPLS(byPath[tc.path])
		if err != nil {
			t.Fatalf("ParseMPLS(%s): %v", tc.path, err)
		}
		if len(pl.PlayItems) != 1 || pl.PlayItems[0].ClipName != tc.clip || pl.DurationTicks() != tc.dur {
			t.Fatalf("%s parsed = %+v (dur=%d)", tc.path, pl, pl.DurationTicks())
		}
	}

	// Verify sound.bdmv (BCLK0100)
	snd := byPath["BDMV/AUXDATA/SOUND.BDMV"]
	if string(snd[:8]) != "BCLK0100" {
		t.Fatalf("sound.bdmv magic = %q", snd[:8])
	}
	dataStart := binary.BigEndian.Uint32(snd[8:12])
	numSounds := snd[45]
	if numSounds != 2 {
		t.Fatalf("sound.bdmv num_sounds = %d, want 2", numSounds)
	}
	for i := 0; i < int(numSounds); i++ {
		off := binary.BigEndian.Uint32(snd[46+i*10+2 : 46+i*10+6])
		sz := binary.BigEndian.Uint32(snd[46+i*10+6 : 46+i*10+10])
		if int(dataStart+off+sz) > len(snd) || sz == 0 {
			t.Fatalf("sound[%d] range [%d..%d] out of bounds (%d)", i, dataStart+off, dataStart+off+sz, len(snd))
		}
	}

	// Verify M2TS IG streams (PID 0x1400) in 00000.m2ts (Top Menu, ui_model=0, 2 pages, 280x72)
	// and 00001.m2ts (Popup Menu, ui_model=1, 1 page, 240x64), including full BD RLE decode!
	verifyM2TSIG(t, "00000.m2ts", byPath["BDMV/STREAM/00000.M2TS"], 0, 2, 280, 72)
	verifyM2TSIG(t, "00001.m2ts", byPath["BDMV/STREAM/00001.M2TS"], 1, 1, 240, 64)
}

func verifyM2TSIG(t *testing.T, name string, m2ts []byte, wantUIModel byte, wantPages byte, wantW, wantH int) {
	t.Helper()
	if len(m2ts) == 0 || len(m2ts)%192 != 0 {
		t.Fatalf("%s size %d not a multiple of 192", name, len(m2ts))
	}
	var pesPackets [][]byte
	var cur []byte
	for off := 0; off < len(m2ts); off += 192 {
		ts := m2ts[off+4 : off+192]
		if ts[0] != 0x47 {
			t.Fatalf("%s packet at %d bad sync 0x%02X", name, off, ts[0])
		}
		pid := (uint16(ts[1]&0x1F) << 8) | uint16(ts[2])
		if pid != 0x1400 {
			continue
		}
		pusi := ts[1]&0x40 != 0
		afc := (ts[3] >> 4) & 0x03
		pStart := 4
		if afc == 3 {
			pStart += 1 + int(ts[4])
		} else if afc != 1 {
			continue
		}
		if pusi {
			if len(cur) > 0 {
				pesPackets = append(pesPackets, cur)
			}
			cur = append([]byte(nil), ts[pStart:]...)
		} else {
			cur = append(cur, ts[pStart:]...)
		}
	}
	if len(cur) > 0 {
		pesPackets = append(pesPackets, cur)
	}
	if len(pesPackets) != 9 { // 1 ICS + 1 PDS + 6 ODS + 1 END
		t.Fatalf("%s IG PES count = %d, want 9", name, len(pesPackets))
	}

	var sawICS, sawPDS, sawEND bool
	odsCount := 0
	for i, pes := range pesPackets {
		if !bytes.Equal(pes[:4], []byte{0x00, 0x00, 0x01, 0xBD}) {
			t.Fatalf("%s PES[%d] bad start code %x", name, i, pes[:4])
		}
		hdrDataLen := int(pes[8])
		seg := pes[9+hdrDataLen:]
		segType := seg[0]
		segLen := int(binary.BigEndian.Uint16(seg[1:3]))
		payload := seg[3 : 3+segLen]
		switch segType {
		case 0x18: // ICS
			w := binary.BigEndian.Uint16(payload[0:2])
			h := binary.BigEndian.Uint16(payload[2:4])
			if w != 1920 || h != 1080 {
				t.Fatalf("%s ICS video = %dx%d, want 1920x1080", name, w, h)
			}
			icLen := int(payload[9])<<16 | int(payload[10])<<8 | int(payload[11])
			ic := payload[12:]
			if len(ic) != icLen {
				t.Fatalf("%s ICS data_len=%d actual=%d", name, icLen, len(ic))
			}
			uiModel := (ic[0] >> 6) & 1
			if uiModel != wantUIModel {
				t.Fatalf("%s ICS ui_model=%d want %d", name, uiModel, wantUIModel)
			}
			// stream_model==0: 1 byte flags + 5 comp_timeout + 5 sel_timeout + 3 user_timeout = 14 -> num_pages at ic[14]
			if ic[14] != wantPages {
				t.Fatalf("%s ICS num_pages=%d want %d", name, ic[14], wantPages)
			}
			sawICS = true
		case 0x14: // PDS
			if (len(payload)-2)%5 != 0 {
				t.Fatalf("%s PDS payload len %d invalid", name, len(payload))
			}
			sawPDS = true
		case 0x15: // ODS
			dataLen := int(payload[4])<<16 | int(payload[5])<<8 | int(payload[6])
			objData := payload[7:]
			if len(objData) != dataLen {
				t.Fatalf("%s ODS data_len=%d actual=%d", name, dataLen, len(objData))
			}
			w := int(binary.BigEndian.Uint16(objData[0:2]))
			h := int(binary.BigEndian.Uint16(objData[2:4]))
			if w != wantW || h != wantH {
				t.Fatalf("%s ODS size=%dx%d want %dx%d", name, w, h, wantW, wantH)
			}
			if err := verifyBDRLE(objData[4:], w, h); err != nil {
				t.Fatalf("%s ODS[%d] RLE invalid: %v", name, odsCount, err)
			}
			odsCount++
		case 0x80: // END
			if segLen != 0 {
				t.Fatalf("%s END len=%d want 0", name, segLen)
			}
			sawEND = true
		}
	}
	if !sawICS || !sawPDS || odsCount != 6 || !sawEND {
		t.Fatalf("%s incomplete display set: ics=%v pds=%v ods=%d end=%v", name, sawICS, sawPDS, odsCount, sawEND)
	}
}

func verifyBDRLE(rle []byte, w, h int) error {
	i := 0
	lines := 0
	x := 0
	for i < len(rle) {
		b := rle[i]
		i++
		if b != 0 {
			x++
			continue
		}
		if i >= len(rle) {
			return os.ErrInvalid
		}
		flag := rle[i]
		i++
		if flag == 0 {
			if x != w {
				return os.ErrInvalid
			}
			x = 0
			lines++
			continue
		}
		isLong := flag&0x40 != 0
		hasColor := flag&0x80 != 0
		run := int(flag & 0x3F)
		if isLong {
			if i >= len(rle) {
				return os.ErrInvalid
			}
			run = (run << 8) | int(rle[i])
			i++
		}
		if hasColor {
			if i >= len(rle) {
				return os.ErrInvalid
			}
			i++
		}
		x += run
	}
	if lines != h || x != 0 {
		return os.ErrInvalid
	}
	return nil
}
