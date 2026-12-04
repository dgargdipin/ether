package ig

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"
)

// Bit writer + synthetic IG stream construction for tests. The fixture is a
// hand-authored popup menu: 1 page, 1 BOG, 2 buttons, animated selected
// state, one in-effect layer object, a fragmented ODS, one nav command.

type bw struct {
	buf []byte
	acc uint32
	n   int
}

func (w *bw) bits(v uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		w.acc = w.acc<<1 | (v >> i & 1)
		w.n++
		if w.n == 8 {
			w.buf = append(w.buf, byte(w.acc))
			w.acc, w.n = 0, 0
		}
	}
}
func (w *bw) u8(v uint8)   { w.bits(uint32(v), 8) }
func (w *bw) u16(v uint16) { w.bits(uint32(v), 16) }
func (w *bw) u24(v uint32) { w.bits(v, 24) }
func (w *bw) bytes(b []byte) {
	for _, c := range b {
		w.u8(c)
	}
}
func (w *bw) out() []byte {
	if w.n > 0 {
		w.buf = append(w.buf, byte(w.acc<<(8-w.n)))
		w.acc, w.n = 0, 0
	}
	return append([]byte(nil), w.buf...)
}

// encodeRLE encodes palette-index pixels into BD object RLE.
func encodeRLE(pix []uint8) []byte {
	var w bw
	for i := 0; i < len(pix); {
		col := pix[i]
		run := 1
		for i+run < len(pix) && pix[i+run] == col && run < 63 {
			run++
		}
		if col != 0 && run == 1 {
			w.u8(col)
		} else if col == 0 {
			w.u8(0)
			w.bits(0, 1)
			w.bits(0, 1)
			w.bits(uint32(run), 6)
		} else {
			w.u8(0)
			w.bits(1, 1)
			w.bits(0, 1)
			w.bits(uint32(run), 6)
			w.u8(col)
		}
		i += run
	}
	return w.out()
}

func seg(typ byte, payload []byte) []byte {
	out := []byte{typ, byte(len(payload) >> 8), byte(len(payload))}
	return append(out, payload...)
}

func odsPayload(id uint16, w, h int, pix []uint8) []byte {
	rle := encodeRLE(pix)
	var b bw
	b.u16(id)
	b.u8(0)
	b.u8(0xC0)
	b.u24(uint32(4 + len(rle)))
	b.u16(uint16(w))
	b.u16(uint16(h))
	b.bytes(rle)
	return b.out()
}

func fill(w, h int, fn func(x, y int) uint8) []uint8 {
	p := make([]uint8, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			p[y*w+x] = fn(x, y)
		}
	}
	return p
}

func syntheticPES() []byte {
	// PDS: palette 0
	var pds bw
	pds.u8(0)
	pds.u8(0)
	entries := []PaletteEntry{
		{Y: 16, Cr: 128, Cb: 128, Alpha: 0},
		{Y: 76, Cr: 255, Cb: 85, Alpha: 255},   // red
		{Y: 150, Cr: 44, Cb: 21, Alpha: 255},   // green-ish
		{Y: 235, Cr: 128, Cb: 128, Alpha: 255}, // white
		{Y: 29, Cr: 107, Cb: 255, Alpha: 255},  // blue
	}
	for i, e := range entries {
		pds.u8(uint8(i))
		pds.u8(e.Y)
		pds.u8(e.Cr)
		pds.u8(e.Cb)
		pds.u8(e.Alpha)
	}

	rect := func(w, h int, border, inner uint8) []uint8 {
		return fill(w, h, func(x, y int) uint8 {
			if x == 0 || y == 0 || x == w-1 || y == h-1 {
				return border
			}
			return inner
		})
	}
	obj10 := odsPayload(10, 120, 40, rect(120, 40, 3, 4)) // button1 normal
	obj11 := odsPayload(11, 400, 60, rect(400, 60, 3, 0)) // layer (title bar)
	obj12 := odsPayload(12, 120, 40, rect(120, 40, 1, 4)) // button1 selected f1
	obj13 := odsPayload(13, 120, 40, rect(120, 40, 2, 4)) // button1 selected f2
	obj14 := odsPayload(14, 120, 40, rect(120, 40, 3, 1)) // button1 activated
	obj15 := odsPayload(15, 120, 40, rect(120, 40, 3, 2)) // button2 normal
	// Fragment obj10's ODS across two segments.
	fragAt := len(obj10) - 5
	frag1 := append([]byte(nil), obj10[:fragAt]...)
	frag1[3] = 0x80                                            // first only
	frag2payload := []byte{obj10[0], obj10[1], obj10[2], 0x40} // id, version, last-only
	frag2payload = append(frag2payload, obj10[fragAt:]...)

	// ICS
	var inner bw     // interactive_composition() after the 24-bit length
	inner.bits(1, 1) // stream_model = out-of-mux
	inner.bits(1, 1) // ui_model = popup
	inner.bits(0, 6)
	inner.u24(0) // user_timeout_duration
	inner.u8(1)  // num_pages
	// page
	inner.u8(0) // page id
	inner.u8(0) // version
	uo := make([]byte, 8)
	uo[3] = 0x40 // bit 25 from MSB (byte3 bit6) = popup_off prohibited... bit index 25
	inner.bytes(uo)
	// in_effects
	inner.u8(1) // num_windows
	inner.u8(0)
	inner.u16(0)
	inner.u16(0)
	inner.u16(1920)
	inner.u16(1080)
	inner.u8(1)     // num_effects
	inner.u24(9000) // duration
	inner.u8(0)     // palette ref
	inner.u8(1)     // num composition objects
	inner.u16(11)
	inner.u8(0)
	inner.bits(0, 1) // crop flag
	inner.bits(0, 1) // forced
	inner.bits(0, 6)
	inner.u16(100)
	inner.u16(80)
	// out_effects: none
	inner.u8(0)
	inner.u8(0)
	inner.u8(2)       // animation_frame_rate_code
	inner.u16(1)      // default selected button 1
	inner.u16(0xFFFF) // default activated: none
	inner.u8(0)       // palette ref
	inner.u8(1)       // num BOGs
	inner.u16(1)      // default valid button = 1
	inner.u8(2)       // num buttons
	writeButton := func(id, numeric uint16, auto bool, x, y uint16, up, down, left, right uint16,
		normS, normE uint16, normRep bool, selSnd uint8, selS, selE uint16, selRep bool,
		actSnd uint8, actS, actE uint16, cmds [][]byte) {
		inner.u16(id)
		inner.u16(numeric)
		if auto {
			inner.bits(1, 1)
		} else {
			inner.bits(0, 1)
		}
		inner.bits(0, 7)
		inner.u16(x)
		inner.u16(y)
		inner.u16(up)
		inner.u16(down)
		inner.u16(left)
		inner.u16(right)
		inner.u16(normS)
		inner.u16(normE)
		if normRep {
			inner.bits(1, 1)
		} else {
			inner.bits(0, 1)
		}
		inner.bits(0, 7)
		inner.u8(selSnd)
		inner.u16(selS)
		inner.u16(selE)
		if selRep {
			inner.bits(1, 1)
		} else {
			inner.bits(0, 1)
		}
		inner.bits(0, 7)
		inner.u8(actSnd)
		inner.u16(actS)
		inner.u16(actE)
		inner.u16(uint16(len(cmds)))
		for _, c := range cmds {
			inner.bytes(c)
		}
	}
	cmd := []byte{0x21, 0x81, 0x00, 0x01, 0, 0, 0, 0, 0, 0, 0, 0x2A}
	writeButton(1, 1, false, 200, 300, 1, 2, 1, 1, 10, 10, false, 0, 12, 13, true, 1, 14, 14, [][]byte{cmd})
	writeButton(2, 2, true, 200, 400, 1, 2, 2, 2, 15, 15, false, 0xFF, 15, 15, false, 0xFF, 15, 15, nil)
	innerBytes := inner.out()

	var ics bw
	ics.u16(1920)
	ics.u16(1080)
	ics.bits(4, 4) // frame rate 29.97
	ics.bits(0, 4)
	ics.u16(7)     // composition number
	ics.bits(2, 2) // epoch start
	ics.bits(0, 6)
	ics.u8(0xC0) // first+last in seq
	ics.u24(uint32(len(innerBytes)))
	ics.bytes(innerBytes)

	var pes bytes.Buffer
	pes.Write(seg(SegPalette, pds.out()))
	pes.Write(seg(SegObject, frag1))
	pes.Write(seg(SegObject, frag2payload))
	pes.Write(seg(SegObject, obj11))
	pes.Write(seg(SegObject, obj12))
	pes.Write(seg(SegObject, obj13))
	pes.Write(seg(SegObject, obj14))
	pes.Write(seg(SegObject, obj15))
	pes.Write(seg(SegICS, ics.out()))
	pes.Write(seg(SegEnd, nil))
	return pes.Bytes()
}

// wrapM2TS wraps one PES (payload = segments) in 192-byte BD TS packets.
func wrapM2TS(pid uint16, pts int64, payload []byte) []byte {
	// PES header with PTS.
	var pes bytes.Buffer
	pes.Write([]byte{0, 0, 1, 0xBD, 0, 0})
	pes.WriteByte(0x80)
	pes.WriteByte(0x80) // PTS present
	pes.WriteByte(5)
	pes.Write(encodeTS(0x2, pts))
	pes.Write(payload)
	length := pes.Len() - 6
	b := pes.Bytes()
	binary.BigEndian.PutUint16(b[4:6], uint16(min(length, 0xFFFF)))

	var out bytes.Buffer
	cc := byte(0)
	for i := 0; i < len(b); {
		chunk := min(184, len(b)-i)
		pkt := make([]byte, 188)
		pkt[0] = 0x47
		pusi := byte(0)
		if i == 0 {
			pusi = 0x40
		}
		pkt[1] = pusi | byte(pid>>8&0x1F)
		pkt[2] = byte(pid)
		if chunk < 184 { // adaptation field stuffing
			afLen := 183 - chunk
			pkt[3] = 0x30 | cc
			pkt[4] = byte(afLen)
			for j := 5; j < 5+afLen && j < 188; j++ {
				pkt[j] = 0xFF
			}
			copy(pkt[5+afLen:], b[i:i+chunk])
		} else {
			pkt[3] = 0x10 | cc
			copy(pkt[4:], b[i:i+chunk])
		}
		cc = (cc + 1) & 0xF
		out.Write([]byte{0, 0, 0, 0}) // TP extra header
		out.Write(pkt)
		i += chunk
	}
	return out.Bytes()
}

func encodeTS(prefix byte, v int64) []byte {
	return []byte{
		prefix<<4 | byte(v>>29&0x0E) | 1,
		byte(v >> 22),
		byte(v>>14&0xFE) | 1,
		byte(v >> 7),
		byte(v<<1&0xFE) | 1,
	}
}

func syntheticSoundBDMV() []byte {
	numSounds := 2
	dataStart := 128
	out := make([]byte, dataStart)
	copy(out, "BCLK")
	copy(out[4:], "0200")
	binary.BigEndian.PutUint32(out[8:12], uint32(dataStart))
	// At 40: length(4) reserved(1) num(1) then per-sound index entries.
	pos := 40
	binary.BigEndian.PutUint32(out[pos:], 100)
	pos += 4
	out[pos] = 0
	pos++
	out[pos] = byte(numSounds)
	pos++
	sounds := [][]int16{{0, 1000, -1000, 2000, -2000, 0}, {500, 500, 500, 500}}
	offset := 0
	var sampleData bytes.Buffer
	for _, s := range sounds {
		// attributes: channels=1(0001) rate=1(0001) bps=1(01) pad(6)
		out[pos] = 0x11
		out[pos+1] = 0x40
		pos += 2
		binary.BigEndian.PutUint32(out[pos:], uint32(offset))
		pos += 4
		binary.BigEndian.PutUint32(out[pos:], uint32(len(s)*2))
		pos += 4
		for _, v := range s {
			var tmp [2]byte
			binary.BigEndian.PutUint16(tmp[:], uint16(v))
			sampleData.Write(tmp[:])
		}
		offset += len(s) * 2
	}
	return append(out, sampleData.Bytes()...)
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
