package overlays

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"strconv"
	"sync"

	"golang.org/x/image/font/opentype"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

type swellRasterKey struct {
	width, rank int
}

type swellLayers struct {
	body, stroke *image.Alpha
	numeral      *image.Alpha16
}

var swellRasters = newPosterRasterCache[swellRasterKey](1<<20, func(layers swellLayers) int64 {
	size := len(layers.body.Pix) + len(layers.stroke.Pix)
	if layers.numeral != nil {
		size += len(layers.numeral.Pix)
	}
	return int64(size)
})

func paintRankedSwell(dst *image.RGBA, rank int) {
	width := dst.Bounds().Dx()
	scale := float64(width) / 500
	layers := swellRasters.get(swellRasterKey{width, rank}, func() swellLayers {
		return rasterizeSwell(width, rank)
	})
	area := layers.body.Rect
	blur := swellGaussian(dst, area, scale)
	for x := 0; x < area.Dx(); x++ {
		alpha := 0.74 - 0.20*min((float64(x)+0.5)/(86*scale), 1)
		tint := image.NewUniform(color.NRGBA{R: 13, G: 17, B: 23, A: uint8(math.Round(alpha * 255))})
		draw.Draw(blur, image.Rect(x, area.Min.Y, x+1, area.Max.Y), tint, image.Point{}, draw.Over)
	}
	if layers.numeral != nil {
		ink := image.NewUniform(color.NRGBA{R: 255, G: 250, B: 242, A: 245})
		draw.DrawMask(blur, area, ink, image.Point{}, layers.numeral, area.Min, draw.Over)
	}
	draw.DrawMask(dst, area, blur, area.Min, layers.body, area.Min, draw.Over)
	ink := image.NewUniform(color.NRGBA{R: 255, G: 255, B: 255, A: 92})
	draw.DrawMask(dst, area, ink, image.Point{}, layers.stroke, area.Min, draw.Over)
}

func rasterizeSwell(posterWidth, rank int) swellLayers {
	scale := float64(posterWidth) / 500
	width, correction := 86.0, 0.0
	switch rank {
	case 1:
		correction = 3
	case 10:
		width, correction = 104, 1
	}

	// Keep the 2.5 px stroke centered at the reference size. At larger
	// sizes cap its outward extent at 1.25 output pixels, so even pixels
	// partially covered by antialiasing stay within 2 px of the curve
	// (measured from pixel centers).
	innerStroke, outerStroke := 1.25*scale, min(1.25*scale, 1.25)
	area := image.Rect(0, int(math.Floor(241*scale)), int(math.Ceil(width*scale+outerStroke)), int(math.Ceil(509*scale)))
	points := [...]swellPoint{
		{0, 241}, {0, 305}, {width, 292}, {width, 375},
		{width, 458}, {0, 445}, {0, 509},
	}
	for i, p := range points {
		points[i] = swellPoint{p.x * scale, p.y*scale - float64(area.Min.Y)}
	}

	raster := vector.NewRasterizer(area.Dx(), area.Dy())
	raster.MoveTo(float32(points[0].x), float32(points[0].y))
	for i := 1; i < len(points); i += 3 {
		a, b, c := points[i], points[i+1], points[i+2]
		raster.CubeTo(float32(a.x), float32(a.y), float32(b.x), float32(b.y), float32(c.x), float32(c.y))
	}
	raster.ClosePath()
	mask := image.NewAlpha(area)
	raster.Draw(mask, area, image.Opaque, image.Point{})

	// Preserve the vector renderer's full coverage precision when the
	// translucent numeral is applied to the artwork-dependent blur.
	raster.Reset(area.Dx(), area.Dy())
	var numeral *image.Alpha16
	if traceSwellNumeral(raster, rank, scale, (width/2-3-correction)*scale, 375*scale-float64(area.Min.Y)) {
		numeral = image.NewAlpha16(area)
		raster.Draw(numeral, area, image.Opaque, image.Point{})
	}

	raster.Reset(area.Dx(), area.Dy())
	strokeSwellCurve(raster, points, innerStroke, outerStroke)
	stroke := image.NewAlpha(area)
	raster.Draw(stroke, area, image.Opaque, image.Point{})
	return swellLayers{body: mask, stroke: stroke, numeral: numeral}
}

type swellPoint struct{ x, y float64 }

// Trace the two offsets of the open cubic path. Each end joins across the
// normal to form a butt cap, with no stroke down the poster edge.
func strokeSwellCurve(raster *vector.Rasterizer, points [7]swellPoint, innerWidth, outerWidth float64) {
	const steps = 128
	var left, right [2*steps + 1]swellPoint
	for i := range left {
		segment := min(i/steps, 1)
		t := float64(i-segment*steps) / steps
		u := 1 - t
		a, b, c, d := points[3*segment], points[3*segment+1], points[3*segment+2], points[3*segment+3]
		x := u*u*u*a.x + 3*u*u*t*b.x + 3*u*t*t*c.x + t*t*t*d.x
		y := u*u*u*a.y + 3*u*u*t*b.y + 3*u*t*t*c.y + t*t*t*d.y
		dx := u*u*(b.x-a.x) + 2*u*t*(c.x-b.x) + t*t*(d.x-c.x)
		dy := u*u*(b.y-a.y) + 2*u*t*(c.y-b.y) + t*t*(d.y-c.y)
		length := math.Hypot(dx, dy)
		nx, ny := dy/length, -dx/length
		left[i] = swellPoint{x - nx*innerWidth, y - ny*innerWidth}
		right[i] = swellPoint{x + nx*outerWidth, y + ny*outerWidth}
	}
	raster.MoveTo(float32(left[0].x), float32(left[0].y))
	for _, p := range left[1:] {
		raster.LineTo(float32(p.x), float32(p.y))
	}
	for i := len(right) - 1; i >= 0; i-- {
		raster.LineTo(float32(right[i].x), float32(right[i].y))
	}
	raster.ClosePath()
}

func traceSwellNumeral(raster *vector.Rasterizer, rank int, scale, cx, cy float64) bool {
	face, err := opentype.Parse(rankDisplayFont)
	if err != nil {
		return false
	}
	var buf sfnt.Buffer
	var run sfnt.Segments
	em := fixed.I(int(face.UnitsPerEm()))
	for i, digit := range strconv.Itoa(rank) {
		index, err := face.GlyphIndex(&buf, digit)
		if err != nil {
			return false
		}
		segments, err := face.LoadGlyph(&buf, index, em, nil)
		if err != nil {
			return false
		}
		for _, segment := range segments {
			if i == 1 {
				// Anton's natural origin for the zero in the approved run.
				for j := range segment.Args {
					segment.Args[j].X += fixed.I(677)
				}
			}
			run = append(run, segment)
		}
	}
	bounds := run.Bounds()
	pixel := 72 * scale / float64(em)
	x := cx - float64(bounds.Min.X+bounds.Max.X)*pixel/2
	y := cy - float64(bounds.Min.Y+bounds.Max.Y)*pixel/2
	for _, segment := range run {
		a, b, c := segment.Args[0], segment.Args[1], segment.Args[2]
		ax, ay := float32(x+float64(a.X)*pixel), float32(y+float64(a.Y)*pixel)
		bx, by := float32(x+float64(b.X)*pixel), float32(y+float64(b.Y)*pixel)
		switch segment.Op {
		case sfnt.SegmentOpMoveTo:
			raster.MoveTo(ax, ay)
		case sfnt.SegmentOpLineTo:
			raster.LineTo(ax, ay)
		case sfnt.SegmentOpQuadTo:
			raster.QuadTo(ax, ay, bx, by)
		case sfnt.SegmentOpCubeTo:
			raster.CubeTo(ax, ay, bx, by, float32(x+float64(c.X)*pixel), float32(y+float64(c.Y)*pixel))
		}
	}
	return true
}

type swellBlurScratch struct {
	horizontal [][3]float32
	padded     []byte
}

var swellBlurPool = sync.Pool{New: func() any { return new(swellBlurScratch) }}

// The existing box blur approximates a Gaussian. Swell uses the specified
// Gaussian kernel and keeps the intermediate pass unrounded. Only the visible
// region and its sampling margin are processed, and source edges are clamped.
func swellGaussian(src *image.RGBA, area image.Rectangle, scale float64) *image.RGBA {
	radius := int(30 * scale)
	sigma := 10 * scale
	weights := make([]float32, 2*radius+1)
	var total float64
	for i := -radius; i <= radius; i++ {
		d := float64(i) / sigma
		weight := math.Exp(-0.5 * d * d)
		weights[i+radius] = float32(weight)
		total += weight
	}
	for i := range weights {
		weights[i] /= float32(total)
	}

	width, height := area.Dx(), area.Dy()
	rows := height + 2*radius
	// Transpose the horizontal pass so the vertical kernel reads contiguous samples.
	scratch := swellBlurPool.Get().(*swellBlurScratch)
	if width*rows*12 <= 512<<10 {
		defer swellBlurPool.Put(scratch)
	}
	scratch.horizontal = resizeScratch(scratch.horizontal, width*rows)
	scratch.padded = resizeScratch(scratch.padded, (width+2*radius)*4)
	horizontal := scratch.horizontal
	for y := range rows {
		sy := min(max(area.Min.Y+y-radius, 0), src.Bounds().Dy()-1)
		row := src.Pix[sy*src.Stride : sy*src.Stride+src.Bounds().Dx()*4]
		first, last := area.Min.X-radius, area.Max.X+radius
		lo, hi := max(0, first), min(src.Bounds().Dx(), last)
		for x := first; x < lo; x++ {
			copy(scratch.padded[(x-first)*4:], row[:4])
		}
		copy(scratch.padded[(lo-first)*4:], row[lo*4:hi*4])
		for x := hi; x < last; x++ {
			copy(scratch.padded[(x-first)*4:], row[len(row)-4:])
		}
		for x := range width {
			var r, g, b float32
			pixels := scratch.padded[x*4:][:4*len(weights)]
			for k, weight := range weights {
				r += float32(pixels[4*k]) * weight
				g += float32(pixels[4*k+1]) * weight
				b += float32(pixels[4*k+2]) * weight
			}
			horizontal[x*rows+y] = [3]float32{r, g, b}
		}
	}

	out := image.NewRGBA(area)
	for x := range width {
		column := horizontal[x*rows : (x+1)*rows]
		for y := range height {
			var r, g, b float32
			for k, weight := range weights {
				p := column[y+k]
				r += p[0] * weight
				g += p[1] * weight
				b += p[2] * weight
			}
			offset := y*out.Stride + x*4
			// Sample premultiplied channels as opaque black-backed color
			// for the panel without changing the cover's alpha.
			out.Pix[offset+0] = uint8(r + 0.5)
			out.Pix[offset+1] = uint8(g + 0.5)
			out.Pix[offset+2] = uint8(b + 0.5)
			out.Pix[offset+3] = 255
		}
	}
	return out
}
