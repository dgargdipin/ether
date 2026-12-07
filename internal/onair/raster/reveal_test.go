package raster

import (
	"bytes"
	"image"
	"image/color"
	"math"
	"testing"
)

func TestRasterRevealSpanMatchesPixelPredicate(t *testing.T) {
	rect := image.Rect(13, 7, 32, 24)
	transforms := []matrix{
		{a: 1, c: .2, e: -4},
		{a: -.7, c: -.3, e: 12},
		{a: 0, c: 1},
		{},
	}
	pixel := color.RGBA{R: 71, A: 125}
	for _, inv := range transforms {
		threshold := inv.point(point{18, 12}).x
		for _, edge := range []float64{threshold, math.Nextafter(threshold, math.Inf(1)), math.Nextafter(threshold, math.Inf(-1)), -100, 100, math.NaN()} {
			for _, rtl := range []bool{false, true} {
				want, got := image.NewRGBA(rect), image.NewRGBA(rect)
				for y := rect.Min.Y; y < rect.Max.Y; y++ {
					for x := rect.Min.X; x < rect.Max.X; x++ {
						got.SetRGBA(x, y, pixel)
						localX := inv.point(point{float64(x), float64(y)}).x
						if (!rtl && localX <= edge) || (rtl && localX >= edge) {
							want.SetRGBA(x, y, pixel)
						}
					}
				}
				reveal(got, inv, edge, rtl)
				if !bytes.Equal(got.Pix, want.Pix) {
					t.Errorf("reveal differs for inverse %+v, edge %g, rtl %t", inv, edge, rtl)
				}
			}
		}
	}
}
