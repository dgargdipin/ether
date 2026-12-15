package images

import (
	"image"
	"image/color"
	"image/draw"
)

// RasterFilters applies a Gaussian-style blur in pixels and composites the
// result at the requested opacity (0–100) when a background color is set.
type RasterFilters struct {
	Blur       int
	Opacity    int
	Background color.RGBA
}

func (f RasterFilters) active() bool {
	return f.Blur > 0 || f.Background.A != 0
}

func (f RasterFilters) apply(src image.Image) image.Image {
	bounds := src.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	draw.Draw(out, out.Bounds(), src, bounds.Min, draw.Src)
	if f.Blur > 0 {
		// Three box passes approximate the Gaussian while sliding sums keep
		// the work linear in the number of pixels.
		radius := max(1, min(f.Blur, 100)-1)
		scratch := image.NewRGBA(image.Rect(0, 0, out.Bounds().Dy(), out.Bounds().Dx()))
		for range 3 {
			blurRowsAndTranspose(scratch, out, radius)
			blurRowsAndTranspose(out, scratch, radius)
		}
	}
	if f.Background.A == 0 {
		return out
	}
	matte := image.NewRGBA(out.Bounds())
	draw.Draw(matte, matte.Bounds(), image.NewUniform(f.Background), image.Point{}, draw.Src)
	opacity := min(100, max(0, f.Opacity))
	mask := image.NewUniform(color.Alpha16{A: uint16((opacity*65535 + 50) / 100)})
	draw.DrawMask(matte, matte.Bounds(), out, image.Point{}, mask, image.Point{}, draw.Over)
	return matte
}

func blurRowsAndTranspose(dst, src *image.RGBA, radius int) {
	width, height := src.Bounds().Dx(), src.Bounds().Dy()
	count := radius*2 + 1
	for y := range height {
		row := src.Pix[y*src.Stride:]
		var sums [4]int
		for x := -radius; x <= radius; x++ {
			start := min(width-1, max(0, x)) * 4
			for c := range sums {
				sums[c] += int(row[start+c])
			}
		}
		for x := range width {
			offset := x*dst.Stride + y*4
			left := max(0, x-radius) * 4
			right := min(width-1, x+radius+1) * 4
			for c := range sums {
				dst.Pix[offset+c] = uint8((sums[c] + count/2) / count)
				sums[c] += int(row[right+c]) - int(row[left+c])
			}
		}
	}
}
