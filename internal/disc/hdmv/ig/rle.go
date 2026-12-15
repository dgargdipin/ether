package ig

import (
	"fmt"
	"image"
	"image/color"
	"math"
)

// Decode expands the object's RLE data into Pixels (palette indices).
// Encoding (BD PG/IG object data):
//
//	nn           n != 0: one pixel of color nn
//	00 00        : end of line
//	00 0LLLLLL   : L pixels of color 0          (00, then bits 0,0 + 6-bit len)
//	00 1LLLLLLLLLLLLLLL : L pixels of color 0   (14-bit len)
//	00 10LLLLLL c: L pixels of color c          (6-bit len + color byte)
//	00 11LL... c : L pixels of color c          (14-bit len + color byte)
//
// A zero-length 6-bit run (bytes 00 00) is the end-of-line marker.
func (o *Object) Decode() error {
	if o.Pixels != nil {
		return nil
	}
	total := o.Width * o.Height
	pix := make([]uint8, total)
	r := newBitReader(o.RLE)
	n, rowStart := 0, 0
	for !r.eof() {
		ln := 1
		var col uint8
		c := r.u8()
		if r.err != nil {
			break
		}
		if c != 0 {
			col = c
		} else {
			if !r.flag() {
				if !r.flag() {
					ln = int(r.bits(6))
				} else {
					ln = int(r.bits(14))
				}
				col = 0
			} else {
				if !r.flag() {
					ln = int(r.bits(6))
				} else {
					ln = int(r.bits(14))
				}
				col = r.u8()
			}
		}
		if r.err != nil {
			return fmt.Errorf("object %d: RLE: %w", o.ID, r.err)
		}
		if ln == 0 {
			// End of line: pad to the next row boundary (pixels already 0).
			if o.Width > 0 {
				// A full row has already advanced n. An empty row still
				// advances by one line from the previous marker.
				rowStart = max(rowStart+o.Width, ((n+o.Width-1)/o.Width)*o.Width)
				n = min(total, rowStart)
			}
			continue
		}
		if n+ln > total {
			return fmt.Errorf("object %d: RLE overruns %dx%d bitmap", o.ID, o.Width, o.Height)
		}
		for i := 0; i < ln; i++ {
			pix[n+i] = col
		}
		n += ln
	}
	// Missing tail pixels stay color 0 (transparent in most palettes); a
	// short object is tolerated rather than failing the whole menu.
	o.Pixels = pix
	return nil
}

// yCrCbToRGBA converts a palette entry (BT.601 limited range, as authored
// for PG/IG graphics) to a straight-alpha color.
func yCrCbToRGBA(e PaletteEntry) color.NRGBA {
	y := float64(int(e.Y) - 16)
	cb := float64(int(e.Cb) - 128)
	cr := float64(int(e.Cr) - 128)
	r := 1.164*y + 1.596*cr
	g := 1.164*y - 0.813*cr - 0.391*cb
	b := 1.164*y + 2.018*cb
	return color.NRGBA{R: clamp8(r), G: clamp8(g), B: clamp8(b), A: e.Alpha}
}

func clamp8(v float64) uint8 {
	return uint8(math.Max(0, math.Min(255, math.Round(v))))
}

// RenderImage renders the object (optionally cropped) with palette pal into
// an NRGBA image. crop = {x,y,w,h}; a zero width renders the full object.
func (o *Object) RenderImage(pal *Palette, crop image.Rectangle) (*image.NRGBA, error) {
	if err := o.Decode(); err != nil {
		return nil, err
	}
	full := image.Rect(0, 0, o.Width, o.Height)
	if crop.Dx() <= 0 || crop.Dy() <= 0 {
		crop = full
	}
	crop = crop.Intersect(full)
	if crop.Empty() {
		return nil, fmt.Errorf("object %d: crop %v outside %dx%d", o.ID, crop, o.Width, o.Height)
	}
	var lut [256]color.NRGBA
	if pal != nil {
		for i, e := range pal.Entries {
			lut[i] = yCrCbToRGBA(e)
		}
	}
	img := image.NewNRGBA(image.Rect(0, 0, crop.Dx(), crop.Dy()))
	for y := 0; y < crop.Dy(); y++ {
		srcRow := (crop.Min.Y+y)*o.Width + crop.Min.X
		dstRow := y * img.Stride
		for x := 0; x < crop.Dx(); x++ {
			c := lut[o.Pixels[srcRow+x]]
			o := dstRow + x*4
			img.Pix[o+0], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3] = c.R, c.G, c.B, c.A
		}
	}
	return img, nil
}

// Bounds returns the smallest rectangle (object coordinates) containing all
// pixels whose palette alpha is non-zero. Used to tighten button rects.
func (o *Object) Bounds(pal *Palette) (image.Rectangle, error) {
	if err := o.Decode(); err != nil {
		return image.Rectangle{}, err
	}
	if pal == nil {
		return image.Rect(0, 0, o.Width, o.Height), nil
	}
	minX, minY, maxX, maxY := o.Width, o.Height, -1, -1
	for y := 0; y < o.Height; y++ {
		for x := 0; x < o.Width; x++ {
			if pal.Entries[o.Pixels[y*o.Width+x]].Alpha != 0 {
				if x < minX {
					minX = x
				}
				if x > maxX {
					maxX = x
				}
				if y < minY {
					minY = y
				}
				if y > maxY {
					maxY = y
				}
			}
		}
	}
	if maxX < 0 {
		return image.Rectangle{}, nil
	}
	return image.Rect(minX, minY, maxX+1, maxY+1), nil
}
