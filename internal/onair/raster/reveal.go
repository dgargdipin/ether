package raster

import (
	"image"
	"math"
	"sort"
)

func reveal(dst *image.RGBA, inv matrix, edge float64, rtl bool) {
	bounds := dst.Rect
	width := bounds.Dx()
	if width == 0 {
		return
	}
	clearLeft := (inv.a > 0) == rtl
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		yTerm := inv.c * float64(y)
		visible := func(x int) bool {
			localX := inv.a*float64(bounds.Min.X+x) + yTerm + inv.e
			if rtl {
				return localX >= edge
			}
			return localX <= edge
		}
		row := dst.Pix[dst.PixOffset(bounds.Min.X, y):][:width*4]
		if math.IsInf(inv.a, 0) || math.IsInf(yTerm, 0) || math.IsInf(inv.e, 0) {
			for x := 0; x < width; x++ {
				if !visible(x) {
					clear(row[x*4 : (x+1)*4])
				}
			}
			continue
		}
		first, last := visible(0), visible(width-1)
		switch {
		case first && last:
			continue
		case !first && !last:
			clear(row)
		default:
			// Solve the affine inequality, then verify both boundary pixels
			// with the original arithmetic to preserve inclusive rounding.
			x := (edge-inv.e-yTerm)/inv.a - float64(bounds.Min.X)
			if clearLeft {
				x = math.Ceil(x)
			} else {
				x = math.Floor(x) + 1
			}
			cut := 1
			if !math.IsNaN(x) {
				cut = int(max(1, min(float64(width-1), x)))
			}
			if visible(cut-1) == clearLeft || visible(cut) != clearLeft {
				cut = sort.Search(width, func(x int) bool { return visible(x) == clearLeft })
			}
			if clearLeft {
				clear(row[:cut*4])
			} else {
				clear(row[cut*4:])
			}
		}
	}
}
