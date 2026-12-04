package render

import "image/color"

// YUV is one PGC CLUT entry as stored in the IFO (Y, Cr, Cb bytes).
type YUV struct{ Y, Cr, Cb uint8 }

// Palette is a PGC colour lookup table: 16 YUV entries. DM2's IFO parser
// supplies it; ParsePalette decodes the on-disc form.
type Palette [16]YUV

// ParsePalette decodes a 64-byte PGC CLUT (16 entries of 0, Y, Cr, Cb).
func ParsePalette(b []byte) (Palette, bool) {
	var p Palette
	if len(b) < 64 {
		return p, false
	}
	for i := 0; i < 16; i++ {
		p[i] = YUV{Y: b[i*4+1], Cr: b[i*4+2], Cb: b[i*4+3]}
	}
	return p, true
}

// RGBA converts one CLUT entry plus a 0-15 DVD contrast (alpha) value to a
// colour. Conversion is BT.601 limited-range, as DVD players apply.
func (c YUV) RGBA(contrast uint8) color.RGBA {
	y := float64(int(c.Y)-16) * 255.0 / 219.0
	cr := float64(int(c.Cr) - 128)
	cb := float64(int(c.Cb) - 128)
	clamp := func(v float64) uint8 {
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return uint8(v + 0.5)
	}
	a := uint8(0)
	if contrast > 0 {
		a = uint8((int(contrast)*255 + 7) / 15)
	}
	return color.RGBA{
		R: clamp(y + 1.596*cr),
		G: clamp(y - 0.813*cr - 0.391*cb),
		B: clamp(y + 2.018*cb),
		A: a,
	}
}
