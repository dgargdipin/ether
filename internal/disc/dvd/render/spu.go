package render

import (
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
)

// Subpicture is one decoded DVD subpicture unit (SPU). Pixels hold pixel
// types (0 background, 1 pattern, 2 emphasis 1, 3 emphasis 2), row-major,
// in the display area Rect within the disc frame.
type Subpicture struct {
	Rect     Rect
	Pixels   []uint8  // len = Rect.Width * Rect.Height
	Colours  [4]uint8 // CLUT indices per pixel type (SET_COLOR)
	Contrast [4]uint8 // alpha 0-15 per pixel type (SET_CONTR)
	Forced   bool     // forced-display flag (FSTA_DSP)
	// StartDelay90k is the delay from the SPU PTS until display starts, in
	// 90 kHz units (first display control sequence delay). EndDelay90k is
	// the delay until display stops, or -1 when the SPU has no stop.
	StartDelay90k int
	EndDelay90k   int
}

// At returns the pixel type at disc coordinates, or 0 outside the SPU area.
func (s *Subpicture) At(x, y int) uint8 {
	if s == nil || x < s.Rect.X || y < s.Rect.Y || x >= s.Rect.X+s.Rect.Width || y >= s.Rect.Y+s.Rect.Height {
		return 0
	}
	return s.Pixels[(y-s.Rect.Y)*s.Rect.Width+(x-s.Rect.X)]
}

// DecodeSPU decodes one complete subpicture unit as carried in the DVD
// subpicture PES stream (private stream 1, substreams 0x20-0x3f), starting
// at the 2-byte SPU size field.
func DecodeSPU(data []byte) (*Subpicture, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("render: SPU too short")
	}
	size := int(binary.BigEndian.Uint16(data))
	if size == 0 || size > len(data) {
		size = len(data)
	}
	if size < 4 {
		return nil, fmt.Errorf("render: SPU size %d out of range", size)
	}
	data = data[:size]
	dcsOff := int(binary.BigEndian.Uint16(data[2:]))
	if dcsOff < 4 || dcsOff >= len(data) {
		return nil, fmt.Errorf("render: SPU display control offset %d out of range", dcsOff)
	}
	sp := &Subpicture{StartDelay90k: 0, EndDelay90k: -1}
	var topOff, bottomOff int
	haveArea := false
	// Walk display control sequences: [delay u16][next u16][commands... 0xff].
	for off := dcsOff; off+4 <= len(data); {
		delay := int(binary.BigEndian.Uint16(data[off:]))
		next := int(binary.BigEndian.Uint16(data[off+2:]))
		i := off + 4
	commands:
		for i < len(data) {
			cmd := data[i]
			i++
			switch cmd {
			case 0xff: // end of sequence
				break commands
			case 0x00: // FSTA_DSP
				sp.Forced = true
				sp.StartDelay90k = delay
			case 0x01: // STA_DSP
				sp.StartDelay90k = delay
			case 0x02: // STP_DSP
				sp.EndDelay90k = delay
			case 0x03: // SET_COLOR: nibbles e2,e1,p,bg
				if i+2 > len(data) {
					return nil, fmt.Errorf("render: truncated SET_COLOR")
				}
				sp.Colours = [4]uint8{data[i+1] & 0xf, data[i+1] >> 4, data[i] & 0xf, data[i] >> 4}
				i += 2
			case 0x04: // SET_CONTR: nibbles e2,e1,p,bg
				if i+2 > len(data) {
					return nil, fmt.Errorf("render: truncated SET_CONTR")
				}
				sp.Contrast = [4]uint8{data[i+1] & 0xf, data[i+1] >> 4, data[i] & 0xf, data[i] >> 4}
				i += 2
			case 0x05: // SET_DAREA: xs12 xe12 ys12 ye12
				if i+6 > len(data) {
					return nil, fmt.Errorf("render: truncated SET_DAREA")
				}
				xs := int(data[i])<<4 | int(data[i+1])>>4
				xe := int(data[i+1]&0xf)<<8 | int(data[i+2])
				ys := int(data[i+3])<<4 | int(data[i+4])>>4
				ye := int(data[i+4]&0xf)<<8 | int(data[i+5])
				sp.Rect = Rect{X: xs, Y: ys, Width: xe - xs + 1, Height: ye - ys + 1}
				haveArea = true
				i += 6
			case 0x06: // SET_DSPXA: top field offset, bottom field offset
				if i+4 > len(data) {
					return nil, fmt.Errorf("render: truncated SET_DSPXA")
				}
				topOff = int(binary.BigEndian.Uint16(data[i:]))
				bottomOff = int(binary.BigEndian.Uint16(data[i+2:]))
				i += 4
			case 0x07: // CHG_COLCON: per-region colour/contrast; skip payload
				if i+2 > len(data) {
					return nil, fmt.Errorf("render: truncated CHG_COLCON")
				}
				n := int(binary.BigEndian.Uint16(data[i:]))
				if n < 2 || n > len(data)-i {
					return nil, fmt.Errorf("render: truncated CHG_COLCON payload")
				}
				i += n
			default:
				return nil, fmt.Errorf("render: unknown SPU display command %#x", cmd)
			}
		}
		if next <= off || next >= len(data) {
			break
		}
		off = next
	}
	if !haveArea || sp.Rect.Width <= 0 || sp.Rect.Height <= 0 {
		return nil, fmt.Errorf("render: SPU has no display area")
	}
	if topOff == 0 {
		topOff = 4
	}
	if bottomOff == 0 {
		bottomOff = topOff
	}
	sp.Pixels = make([]uint8, sp.Rect.Width*sp.Rect.Height)
	if err := decodeRLE(data, topOff, bottomOff, dcsOff, sp); err != nil {
		return nil, err
	}
	return sp, nil
}

// nibbleReader reads the SPU run-length stream, alternating fields per line.
type rleReader struct {
	data   []byte
	limit  int
	off    int
	nibble bool // true when the low nibble of data[off] is next
}

func (r *rleReader) next() (int, bool) {
	if r.off >= r.limit {
		return 0, false
	}
	b := r.data[r.off]
	if !r.nibble {
		r.nibble = true
		return int(b >> 4), true
	}
	r.nibble = false
	r.off++
	return int(b & 0xf), true
}

func (r *rleReader) align() {
	if r.nibble {
		r.nibble = false
		r.off++
	}
}

// readRun decodes one RLE code into a run length and pixel type. A run of 0
// means "to end of line".
func (r *rleReader) readRun() (run, pix int, ok bool) {
	n, ok := r.next()
	if !ok {
		return 0, 0, false
	}
	v := n
	if v < 0x4 {
		n, ok = r.next()
		if !ok {
			return 0, 0, false
		}
		v = v<<4 | n
		if v < 0x10 {
			n, ok = r.next()
			if !ok {
				return 0, 0, false
			}
			v = v<<4 | n
			if v < 0x40 {
				n, ok = r.next()
				if !ok {
					return 0, 0, false
				}
				v = v<<4 | n
			}
		}
	}
	return v >> 2, v & 0x3, true
}

func decodeRLE(data []byte, topOff, bottomOff, limit int, sp *Subpicture) error {
	w, h := sp.Rect.Width, sp.Rect.Height
	fields := [2]*rleReader{
		{data: data, limit: limit, off: topOff},
		{data: data, limit: limit, off: bottomOff},
	}
	for y := 0; y < h; y++ {
		r := fields[y&1]
		x := 0
		for x < w {
			run, pix, ok := r.readRun()
			if !ok {
				// Truncated streams leave the rest as background.
				return nil
			}
			if run == 0 {
				run = w - x
			}
			if x+run > w {
				run = w - x
			}
			for ; run > 0; run-- {
				sp.Pixels[y*w+x] = uint8(pix)
				x++
			}
		}
		r.align()
	}
	return nil
}

// RenderRGBA renders the subpicture with explicit per-pixel-type colours and
// contrasts (CLUT indices resolved through pal). Only pixels within clip (in
// disc coordinates) are drawn; pass the full SPU rect for no clipping. The
// returned image has the size of clip.
func (s *Subpicture) RenderRGBA(pal Palette, colours, contrasts [4]uint8, clip Rect) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, clip.Width, clip.Height))
	var lut [4]color.RGBA
	for i := 0; i < 4; i++ {
		lut[i] = pal[colours[i]&0xf].RGBA(contrasts[i] & 0xf)
	}
	for y := 0; y < clip.Height; y++ {
		for x := 0; x < clip.Width; x++ {
			c := lut[s.At(clip.X+x, clip.Y+y)]
			if c.A == 0 {
				continue
			}
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

// OpaqueBounds returns the sub-rect of clip that contains at least one pixel
// with non-zero contrast under the given contrasts, and whether any exists.
func (s *Subpicture) OpaqueBounds(contrasts [4]uint8, clip Rect) (Rect, bool) {
	minX, minY := clip.Width, clip.Height
	maxX, maxY := -1, -1
	for y := 0; y < clip.Height; y++ {
		for x := 0; x < clip.Width; x++ {
			if contrasts[s.At(clip.X+x, clip.Y+y)] == 0 {
				continue
			}
			if x < minX {
				minX = x
			}
			if y < minY {
				minY = y
			}
			if x > maxX {
				maxX = x
			}
			if y > maxY {
				maxY = y
			}
		}
	}
	if maxX < 0 {
		return Rect{}, false
	}
	return Rect{X: clip.X + minX, Y: clip.Y + minY, Width: maxX - minX + 1, Height: maxY - minY + 1}, true
}
