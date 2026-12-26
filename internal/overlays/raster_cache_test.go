package overlays

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"math"
	"testing"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

func TestCachedPosterGlyphsMatchUncachedFace(t *testing.T) {
	s := New(nil, Options{})
	for _, size := range []float64{12, 19.5, 37} {
		original, err := opentype.NewFace(s.parsedFont, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
		if err != nil {
			t.Fatal(err)
		}
		cached, err := s.renderFace(size)
		if err != nil {
			t.Fatal(err)
		}
		want, got := image.NewRGBA(image.Rect(0, 0, 320, 100)), image.NewRGBA(image.Rect(0, 0, 320, 100))
		for _, offset := range []fixed.Int26_6{0, 17, 33} {
			point := fixed.Point26_6{X: fixed.I(3) + offset, Y: fixed.I(50) + offset}
			ink := image.NewUniform(color.NRGBA{R: 232, G: 204, B: 195, A: 190})
			(&font.Drawer{Dst: want, Dot: point, Face: original, Src: ink}).DrawString("IMDb 8.6 ★ PG-13")
			(&font.Drawer{Dst: got, Dot: point, Face: cached, Src: ink}).DrawString("IMDb 8.6 ★ PG-13")
		}
		original.Close()
		cached.Close()
		if !bytes.Equal(want.Pix, got.Pix) {
			t.Fatalf("cached face differs at size %g", size)
		}
	}
}

func TestCachedRoundedFrameMatchesFullMask(t *testing.T) {
	bounds := image.Rect(0, 0, 155, 236)
	for _, radius := range []int{0, 10, 45, 75} {
		rect := bounds.Inset(4)
		const thickness = 7
		inner := rect.Inset(thickness)
		mask := image.NewAlpha(rect)
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			for x := rect.Min.X; x < rect.Max.X; x++ {
				outer := roundedRectCoverage(rect, radius, x, y)
				in := roundedRectCoverage(inner, max(0, radius-thickness), x, y)
				mask.SetAlpha(x, y, color.Alpha{A: uint8(math.Round(255 * max(0, outer-in)))})
			}
		}
		want, got := image.NewRGBA(bounds), image.NewRGBA(bounds)
		ink := color.NRGBA{R: 220, G: 194, B: 93, A: 150}
		draw.DrawMask(want, rect, image.NewUniform(ink), image.Point{}, mask, rect.Min, draw.Over)
		drawRoundedFrame(got, rect, radius, thickness, ink)
		if !bytes.Equal(want.Pix, got.Pix) {
			t.Fatalf("cached frame differs at radius %d", radius)
		}
	}
}
