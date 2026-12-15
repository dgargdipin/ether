package render

import (
	"bytes"
	"encoding/binary"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

// buildPCI constructs PCI bytes (979) for a 2-button menu.
func buildPCI() []byte {
	data := make([]byte, 979)
	be := binary.BigEndian
	be.PutUint32(data[0:], 42)      // LBN
	be.PutUint32(data[12:], 90000)  // vobu_s_ptm 1s
	be.PutUint32(data[16:], 180000) // vobu_e_ptm 2s
	off := 96
	be.PutUint16(data[off:], 1) // hli_ss
	be.PutUint32(data[off+2:], 90000)
	be.PutUint32(data[off+6:], 180000)
	be.PutUint32(data[off+10:], 180000)
	// btngr_ns=1 at bits 12-13, btngr1_dsc=0
	be.PutUint16(data[off+14:], 1<<12)
	data[off+16] = 0 // btn_ofn
	data[off+17] = 2 // btn_ns
	data[off+18] = 2 // nsl_btn_ns
	data[off+20] = 1 // fosl_btnn
	data[off+21] = 0 // foac_btnn
	off += 22
	// Schemes: [group0 selected, activated, then groups 1,2 zero]
	// selected: colours bg0 p1 e1=2 e2=3; contrasts bg0 p15 e1=15 e2=0
	sel := uint32(3)<<28 | uint32(2)<<24 | uint32(1)<<20 | uint32(15)<<8 | uint32(15)<<4
	// activated: colours all entry 3, pattern contrast 15
	act := uint32(3)<<28 | uint32(3)<<24 | uint32(3)<<20 | uint32(3)<<16 | uint32(15)<<8 | uint32(15)<<4
	be.PutUint32(data[off:], sel)
	be.PutUint32(data[off+4:], act)
	off += 24
	writeBtn := func(i, x0, y0, x1, y1, up, down, left, right int, cmd byte) {
		b := data[off+i*18:]
		v1 := uint64(1)<<46 | uint64(x0)<<36 | uint64(x1)<<24 | uint64(y0)<<12 | uint64(y1)
		for k := 0; k < 6; k++ {
			b[k] = byte(v1 >> (40 - 8*k))
		}
		be.PutUint32(b[6:], uint32(up)<<24|uint32(down)<<16|uint32(left)<<8|uint32(right))
		b[10] = cmd
	}
	writeBtn(0, 100, 100, 199, 129, 1, 2, 1, 1, 0x71)
	writeBtn(1, 100, 140, 199, 169, 1, 2, 2, 2, 0x72)
	return data
}

func buildDSI() []byte {
	data := make([]byte, 1017)
	be := binary.BigEndian
	be.PutUint32(data[4:], 42) // LBN
	be.PutUint32(data[8:], 1)  // vobu_ea: 2 sectors total
	be.PutUint16(data[24:], 7) // vob id
	data[27] = 3               // cell id
	return data
}

func buildNAVSector() []byte {
	sector := make([]byte, 2048)
	copy(sector, []byte{0, 0, 1, 0xba})
	off := 14
	pci := buildPCI()
	copy(sector[off:], []byte{0, 0, 1, 0xbf, 0x03, 0xd4, 0x00})
	copy(sector[off+7:], pci)
	off += 6 + 980
	dsi := buildDSI()
	binary.BigEndian.PutUint16(sector[off+4:], 1018)
	copy(sector[off:], []byte{0, 0, 1, 0xbf})
	sector[off+6] = 0x01
	copy(sector[off+7:], dsi)
	return sector
}

// encodeField RLE-encodes lines (already split per field) of pixel types.
func encodeField(lines [][]uint8) []byte {
	var nibbles []uint8
	emit := func(run, pix int) {
		v := run<<2 | pix
		switch {
		case run >= 1 && run <= 3:
			nibbles = append(nibbles, uint8(v))
		case run >= 4 && run <= 15:
			nibbles = append(nibbles, uint8(v>>4), uint8(v&0xf))
		case run >= 16 && run <= 63:
			nibbles = append(nibbles, 0, uint8(v>>4), uint8(v&0xf))
		default:
			nibbles = append(nibbles, 0, uint8(v>>8), uint8(v>>4&0xf), uint8(v&0xf))
		}
	}
	for _, line := range lines {
		start := len(nibbles)
		for x := 0; x < len(line); {
			pix := int(line[x])
			run := 1
			for x+run < len(line) && int(line[x+run]) == pix && run < 255 {
				run++
			}
			emit(run, pix)
			x += run
		}
		if (len(nibbles)-start)%2 != 0 {
			nibbles = append(nibbles, 0) // byte-align at line end: pad nibble
			// note: pad nibble pairs with previous; decoder aligns by byte
		}
		_ = start
	}
	out := make([]byte, (len(nibbles)+1)/2)
	for i, n := range nibbles {
		if i%2 == 0 {
			out[i/2] = n << 4
		} else {
			out[i/2] |= n
		}
	}
	return out
}

// buildSPU makes an SPU covering (90,90)-(209,179); button rects are pattern
// pixels, the rest background.
func buildSPU() []byte {
	w, h := 120, 90
	pix := make([][]uint8, h)
	for y := 0; y < h; y++ {
		pix[y] = make([]uint8, w)
		for x := 0; x < w; x++ {
			ax, ay := 90+x, 90+y
			if (ax >= 100 && ax <= 199 && ay >= 100 && ay <= 129) ||
				(ax >= 100 && ax <= 199 && ay >= 140 && ay <= 169) {
				pix[y][x] = 1
			}
		}
	}
	var topLines, botLines [][]uint8
	for y := 0; y < h; y += 2 {
		topLines = append(topLines, pix[y])
	}
	for y := 1; y < h; y += 2 {
		botLines = append(botLines, pix[y])
	}
	top := encodeField(topLines)
	bot := encodeField(botLines)
	topOff := 4
	botOff := topOff + len(top)
	dcsOff := botOff + len(bot)
	var dcs []byte
	dcs = append(dcs, 0, 0) // delay
	dcs = append(dcs, byte(dcsOff>>8), byte(dcsOff))
	dcs = append(dcs, 0x01)             // STA_DSP
	dcs = append(dcs, 0x03, 0x32, 0x10) // SET_COLOR e2=3 e1=2 p=1 bg=0
	dcs = append(dcs, 0x04, 0x08, 0x80) // SET_CONTR e2=0 e1=8 p=8 bg=0
	xs, xe, ys, ye := 90, 209, 90, 179
	dcs = append(dcs, 0x05, byte(xs>>4), byte((xs&0xf)<<4|(xe>>8)), byte(xe), byte(ys>>4), byte((ys&0xf)<<4|(ye>>8)), byte(ye))
	dcs = append(dcs, 0x06, byte(topOff>>8), byte(topOff), byte(botOff>>8), byte(botOff))
	dcs = append(dcs, 0xff)
	total := dcsOff + len(dcs)
	out := make([]byte, total)
	binary.BigEndian.PutUint16(out[0:], uint16(total))
	binary.BigEndian.PutUint16(out[2:], uint16(dcsOff))
	copy(out[topOff:], top)
	copy(out[botOff:], bot)
	copy(out[dcsOff:], dcs)
	return out
}

func buildSPUSector(spu []byte) []byte {
	sector := make([]byte, 2048)
	copy(sector, []byte{0, 0, 1, 0xba})
	off := 14
	payloadLen := 3 + 5 + 1 + len(spu)
	copy(sector[off:], []byte{0, 0, 1, 0xbd})
	binary.BigEndian.PutUint16(sector[off+4:], uint16(payloadLen))
	p := off + 6
	sector[p] = 0x80
	sector[p+1] = 0x80 // PTS only
	sector[p+2] = 5
	sector[p+3] = 0x20
	sector[p+8] = 0x20 // substream 0
	copy(sector[p+9:], spu)
	return sector
}

func testPalette() Palette {
	var p Palette
	p[0] = YUV{Y: 16, Cr: 128, Cb: 128} // black
	p[1] = YUV{Y: 81, Cr: 240, Cb: 90}  // red
	p[2] = YUV{Y: 145, Cr: 54, Cb: 34}  // green
	p[3] = YUV{Y: 41, Cr: 110, Cb: 240} // blue
	return p
}

func TestParseNAVPack(t *testing.T) {
	nav, err := ParseNAVPack(buildNAVSector())
	if err != nil {
		t.Fatal(err)
	}
	if nav.PCI.LBN != 42 || nav.DSI.VOBID != 7 || nav.DSI.CellID != 3 {
		t.Fatalf("ids: %+v / %+v", nav.PCI, nav.DSI)
	}
	h := nav.PCI.Highlight
	if !h.Present() || h.ButtonCount != 2 || h.ForcedSelect != 1 {
		t.Fatalf("highlight: %+v", h)
	}
	b := h.ButtonsForDisplay(Display43Only)
	if len(b) != 2 || b[0].Number != 1 || b[0].X0 != 100 || b[0].Y1 != 129 || b[0].Down != 2 || b[1].Up != 1 {
		t.Fatalf("buttons: %+v", b)
	}
	if b[0].Command[0] != 0x71 {
		t.Fatalf("cmd %x", b[0].Command)
	}
	sel := h.Schemes[0][0]
	if sel.Colours != [4]uint8{0, 1, 2, 3} || sel.Contrasts != [4]uint8{0, 15, 15, 0} {
		t.Fatalf("scheme %+v", sel)
	}
	if got := nav.PCI.ButtonAtNormalized(150.0/720, 150.0/480, Display43Only, 720, 480); got != 2 {
		t.Fatalf("pointer hit = %d, want 2", got)
	}
}

func TestDecodeSPU(t *testing.T) {
	sp, err := DecodeSPU(buildSPU())
	if err != nil {
		t.Fatal(err)
	}
	if sp.Rect != (Rect{X: 90, Y: 90, Width: 120, Height: 90}) {
		t.Fatalf("rect %+v", sp.Rect)
	}
	if sp.At(150, 110) != 1 || sp.At(95, 95) != 0 || sp.At(150, 155) != 1 || sp.At(150, 135) != 0 {
		t.Fatalf("pixels wrong: %d %d %d %d", sp.At(150, 110), sp.At(95, 95), sp.At(150, 155), sp.At(150, 135))
	}
	if sp.Colours != [4]uint8{0, 1, 2, 3} || sp.Contrast[1] != 8 {
		t.Fatalf("colours/contrast %+v %+v", sp.Colours, sp.Contrast)
	}
}

func TestRenderMenuCell(t *testing.T) {
	vob := append(buildNAVSector(), buildSPUSector(buildSPU())...)
	assets := map[string][]byte{}
	store := func(ct string, data []byte) (string, error) {
		url := "asset://atlas.png"
		assets[url] = data
		return url, nil
	}
	rm, err := RenderMenuCell(MenuCellInput{
		Source: bytes.NewReader(vob), Start: 0, End: int64(len(vob)),
		SubpictureStream: -1, Palette: testPalette(),
		Width: 720, Height: 480, Aspect: "4:3", Assets: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	sc := rm.Scene
	if len(sc.Buttons) != 2 || sc.Focus != "button-1" {
		t.Fatalf("scene buttons %+v focus %q", sc.Buttons, sc.Focus)
	}
	if sc.Buttons[0].Neighbours.Down != "button-2" || sc.Buttons[0].Number != 1 {
		t.Fatalf("neighbours %+v", sc.Buttons[0])
	}
	if sc.Buttons[0].Selected == nil || sc.Buttons[0].Activated == nil || sc.Buttons[0].Normal == nil {
		t.Fatalf("sprites missing: %+v", sc.Buttons[0])
	}
	atlasPNG := assets["asset://atlas.png"]
	img, err := png.Decode(bytes.NewReader(atlasPNG))
	if err != nil {
		t.Fatal(err)
	}
	// Selected sprite of button 1: centre pixel is CLUT[1] (red) opaque.
	fr := sc.Buttons[0].Selected.Frames[0].Rect
	r, g, b, a := img.At(fr.X+fr.Width/2, fr.Y+fr.Height/2).RGBA()
	if a != 0xffff || r>>8 < 200 || g>>8 > 80 {
		t.Fatalf("selected centre pixel r=%d g=%d b=%d a=%d, want opaque red", r>>8, g>>8, b>>8, a)
	}
	if rm.Background.Still || rm.Background.DurationSeconds != 1.0 {
		t.Fatalf("background %+v", rm.Background)
	}
	// Save a sample render for the coordinator when thread storage exists.
	if dir := os.Getenv("BB_THREAD_STORAGE"); dir != "" {
		_ = os.WriteFile(filepath.Join(dir, "dm3-sample-atlas.png"), atlasPNG, 0o644)
		_ = os.WriteFile(filepath.Join(dir, "dm3-sample-menu.VOB"), vob, 0o644)
	}
}

func TestMapRectToDisplay(t *testing.T) {
	r := Rect{X: 0, Y: 100, Width: 720, Height: 40}
	lb := MapRectToDisplay(r, DisplayLetterbox, 720, 480)
	if lb.Y != 60+75 || lb.Height != 30 {
		t.Fatalf("letterbox %+v", lb)
	}
	ps := MapRectToDisplay(Rect{X: 90, Y: 0, Width: 75, Height: 10}, DisplayPanScan, 720, 480)
	if ps.X != 0 || ps.Width != 100 {
		t.Fatalf("panscan %+v", ps)
	}
}

func TestPaletteConversion(t *testing.T) {
	c := YUV{Y: 81, Cr: 240, Cb: 90}.RGBA(15)
	if c.A != 255 || c.R < 200 || c.G > 80 || c.B > 80 {
		t.Fatalf("red conversion %+v", c)
	}
	if (YUV{Y: 235, Cr: 128, Cb: 128}.RGBA(0)).A != 0 {
		t.Fatal("contrast 0 must be transparent")
	}
}

func TestDecodeSPURejectsSizeShorterThanHeader(t *testing.T) {
	for _, size := range []byte{1, 2, 3} {
		if _, err := DecodeSPU([]byte{0, size, 0, 4}); err == nil {
			t.Errorf("accepted SPU size %d", size)
		}
	}
}
