package overlays

import (
	"bytes"
	"image"
	"image/draw"
	"testing"

	xdraw "golang.org/x/image/draw"
)

func TestPosterScaleMatchesCatmullRom(t *testing.T) {
	for _, ratio := range []image.YCbCrSubsampleRatio{
		image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio444,
	} {
		src := image.NewYCbCr(image.Rect(3, 5, 167, 251), ratio)
		for i := range src.Y {
			src.Y[i] = uint8(i*17 ^ i/11)
		}
		for i := range src.Cb {
			src.Cb[i], src.Cr[i] = uint8(i*67^i/13), uint8(i*37^i/7)
		}
		crop := src.Rect.Inset(5)
		for _, size := range []image.Point{{X: 19, Y: 31}, {X: 240, Y: 360}, {X: 48, Y: 48}} {
			rect := image.Rectangle{Max: size}.Add(image.Pt(2, 3))
			want, got := image.NewRGBA(rect), image.NewRGBA(rect)
			xdraw.CatmullRom.Scale(want, rect, src, crop, draw.Src, nil)
			scalePoster(got, rect, src, crop, draw.Src)
			if !bytes.Equal(got.Pix, want.Pix) {
				t.Fatalf("pixels differ at %s for %v", ratio, size)
			}
		}
	}
}
