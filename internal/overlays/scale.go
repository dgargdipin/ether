package overlays

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"sync"

	xdraw "golang.org/x/image/draw"
)

type cubicTap struct {
	at     int
	weight float64
}

type cubicSample struct {
	taps    []cubicTap
	inverse float64
}

func cubicSamples(dst, src int) []cubicSample {
	ratio := float64(src) / float64(dst)
	support := 2 * max(1, ratio)
	kernelScale := 1 / max(1, ratio)
	samples := make([]cubicSample, dst)
	taps := make([]cubicTap, 0, max(4*dst, 4*src))
	for x := range samples {
		center := float64((float64(x)+0.5)*ratio) - 0.5
		first := max(0, int(math.Floor(center-support)))
		last := min(src, int(math.Ceil(center+support)))
		start := len(taps)
		var sum float64
		for at := first; at < last; at++ {
			t := math.Abs((center - float64(at)) * kernelScale)
			if t >= 2 {
				continue
			}
			weight := xdraw.CatmullRom.At(t)
			if weight != 0 {
				taps = append(taps, cubicTap{at, weight})
				sum += weight
			}
		}
		samples[x] = cubicSample{taps[start:], 1 / sum}
	}
	return samples
}

type cubicSize struct{ target, source int }

var cubicKernels = newPosterRasterCache[cubicSize](512<<10, func(samples []cubicSample) int64 {
	if len(samples) == 0 {
		return 0
	}
	// The first sample retains the backing array shared by all taps.
	return int64(32*len(samples) + 16*cap(samples[0].taps))
})

func posterCubicSamples(target, source int) []cubicSample {
	return cubicKernels.get(cubicSize{target, source}, func() []cubicSample {
		return cubicSamples(target, source)
	})
}

type cubicScratch struct {
	horizontal [][3]float64
	rgb        [][3]uint32
	vertical   [][3]float64
}

var posterScaleScratch = sync.Pool{New: func() any { return new(cubicScratch) }}

// scalePoster keeps the same Catmull–Rom filter and rounding as x/image.
// For opaque JPEGs, a rolling set of filtered scanlines replaces a full
// float64 intermediate. Convert each source pixel to RGB just once per row.
func scalePoster(dst *image.RGBA, rect image.Rectangle, src image.Image, crop image.Rectangle, op draw.Op) {
	jpeg, ok := src.(*image.YCbCr)
	if !ok || rect.Empty() || crop.Empty() || !rect.In(dst.Bounds()) || !crop.In(jpeg.Bounds()) {
		xdraw.CatmullRom.Scale(dst, rect, src, crop, op, nil)
		return
	}
	if rect.Size() == crop.Size() {
		draw.Draw(dst, rect, jpeg, crop.Min, draw.Src)
		return
	}
	w := rect.Dx()
	xSamples := posterCubicSamples(w, crop.Dx())
	ySamples := posterCubicSamples(rect.Dy(), crop.Dy())
	// A tap can have zero weight inside a span, so size the ring from the
	// distance between its first and last contributing rows.
	rows := 1
	for _, sample := range ySamples {
		rows = max(rows, sample.taps[len(sample.taps)-1].at-sample.taps[0].at+1)
	}
	scratch := posterScaleScratch.Get().(*cubicScratch)
	if rows*w*24+crop.Dx()*12+w*24 <= 1<<20 {
		defer posterScaleScratch.Put(scratch)
	}
	scratch.horizontal = resizeScratch(scratch.horizontal, rows*w)
	scratch.rgb = resizeScratch(scratch.rgb, crop.Dx())
	scratch.vertical = resizeScratch(scratch.vertical, w)

	nextRow := ySamples[0].taps[0].at
	for y, sample := range ySamples {
		nextRow = max(nextRow, sample.taps[0].at)
		last := sample.taps[len(sample.taps)-1].at
		for ; nextRow <= last; nextRow++ {
			row := scratch.horizontal[(nextRow%rows)*w:][:w]
			filterPosterRow(row, scratch.rgb, jpeg, crop.Min.X, crop.Min.Y+nextRow, xSamples)
		}
		clear(scratch.vertical)
		for _, tap := range sample.taps {
			row := scratch.horizontal[(tap.at%rows)*w:][:w]
			for x, pixel := range row {
				out := &scratch.vertical[x]
				out[0] += float64(pixel[0] * tap.weight)
				out[1] += float64(pixel[1] * tap.weight)
				out[2] += float64(pixel[2] * tap.weight)
			}
		}
		offset := dst.PixOffset(rect.Min.X, rect.Min.Y+y)
		pixels := dst.Pix[offset:][:w*4]
		for x, pixel := range scratch.vertical {
			pixels[4*x] = cubicByte(pixel[0], sample.inverse)
			pixels[4*x+1] = cubicByte(pixel[1], sample.inverse)
			pixels[4*x+2] = cubicByte(pixel[2], sample.inverse)
			pixels[4*x+3] = 255
		}
	}
}

func filterPosterRow(dst [][3]float64, rgb [][3]uint32, src *image.YCbCr, start, y int, samples []cubicSample) {
	yy := src.YOffset(start, y)
	for i := range rgb {
		c := src.COffset(start+i, y)
		r, g, b, _ := (color.YCbCr{Y: src.Y[yy+i], Cb: src.Cb[c], Cr: src.Cr[c]}).RGBA()
		rgb[i] = [3]uint32{r, g, b}
	}
	for x, sample := range samples {
		var r, g, b float64
		for _, tap := range sample.taps {
			pixel := rgb[tap.at]
			r += float64(float64(pixel[0]) * tap.weight)
			g += float64(float64(pixel[1]) * tap.weight)
			b += float64(float64(pixel[2]) * tap.weight)
		}
		normal := sample.inverse / 65535
		dst[x] = [3]float64{r * normal, g * normal, b * normal}
	}
}

func cubicByte(sum, inverse float64) uint8 {
	rounded := int(float64(65535*float64(sum*inverse)) + .5)
	return uint8(min(65535, max(0, rounded)) >> 8)
}

func resizeScratch[T any](buf []T, length int) []T {
	if cap(buf) < length {
		return make([]T, length)
	}
	return buf[:length]
}
