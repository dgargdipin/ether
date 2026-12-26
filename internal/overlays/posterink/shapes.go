package posterink

import (
	"image"
	"image/color"
	"image/draw"
	"math"

	xdraw "golang.org/x/image/draw"
)

func nearest(v float64) int  { return int(math.Round(v)) }
func unit(v float64) float64 { return min(1, max(0, v)) }

func blend(dst draw.Image, x, y int, ink color.NRGBA, opacity float64) {
	if opacity <= 0 || !image.Pt(x, y).In(dst.Bounds()) {
		return
	}
	ink.A = uint8(nearest(float64(ink.A) * unit(opacity)))
	if rgba, ok := dst.(*image.RGBA); ok {
		i := rgba.PixOffset(x, y)
		a := int(ink.A)
		for n, v := range [4]uint8{ink.R, ink.G, ink.B, 255} {
			rgba.Pix[i+n] = uint8((int(v)*a + int(rgba.Pix[i+n])*(255-a) + 127) / 255)
		}
		return
	}
	draw.Draw(dst, image.Rect(x, y, x+1, y+1), image.NewUniform(ink), image.Point{}, draw.Over)
}

func roundDistance(x, y, left, top, right, bottom, radius float64) float64 {
	dx := math.Abs(x-(left+right)/2) - (right-left)/2 + radius
	dy := math.Abs(y-(top+bottom)/2) - (bottom-top)/2 + radius
	return math.Hypot(max(dx, 0), max(dy, 0)) + min(max(dx, dy), 0) - radius
}

func RoundRect(dst draw.Image, r image.Rectangle, radius float64, ink color.NRGBA) {
	radius = min(radius, float64(min(r.Dx(), r.Dy()))/2)
	for y := max(r.Min.Y, dst.Bounds().Min.Y); y < min(r.Max.Y, dst.Bounds().Max.Y); y++ {
		for x := max(r.Min.X, dst.Bounds().Min.X); x < min(r.Max.X, dst.Bounds().Max.X); x++ {
			d := roundDistance(float64(x)+.5, float64(y)+.5, float64(r.Min.X), float64(r.Min.Y), float64(r.Max.X), float64(r.Max.Y), radius)
			blend(dst, x, y, ink, .5-d)
		}
	}
}

type clippedDraw struct {
	draw.Image
	rect image.Rectangle
}

func (d clippedDraw) Bounds() image.Rectangle { return d.rect }

func (d clippedDraw) Set(x, y int, c color.Color) {
	if image.Pt(x, y).In(d.rect) {
		d.Image.Set(x, y, c)
	}
}

func clipDraw(dst draw.Image, rect image.Rectangle) draw.Image {
	rect = rect.Intersect(dst.Bounds())
	if rgba, ok := dst.(*image.RGBA); ok {
		return rgba.SubImage(rect).(*image.RGBA)
	}
	return clippedDraw{Image: dst, rect: rect}
}

func paintFittedImage(dst draw.Image, box image.Rectangle, src image.Image, a Alignment, offset int) {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	scale := min(1, float64(box.Dx())/float64(w), float64(box.Dy())/float64(h))
	tw, th := max(1, nearest(scale*float64(w))), max(1, nearest(scale*float64(h)))
	x, y := alignX(box, tw, a), box.Min.Y+(box.Dy()-th)/2+offset
	xdraw.BiLinear.Scale(dst, image.Rect(x, y, x+tw, y+th), src, src.Bounds(), draw.Over, nil)
}

func paintStar(dst draw.Image, r image.Rectangle, ink color.NRGBA) {
	type vertex struct{ x, y float64 }
	var polygon [10]vertex
	for i := range polygon {
		a := -math.Pi/2 + float64(i)*math.Pi/5
		radius := .5
		if i%2 != 0 {
			radius = .22
		}
		polygon[i] = vertex{.5 + radius*math.Cos(a), .5 + radius*math.Sin(a)}
	}
	inside := func(x, y float64) bool {
		hit := false
		for i, a := range polygon {
			b := polygon[(i+1)%len(polygon)]
			if (a.y > y) != (b.y > y) && x < (b.x-a.x)*(y-a.y)/(b.y-a.y)+a.x {
				hit = !hit
			}
		}
		return hit
	}
	raster := r.Intersect(dst.Bounds())
	for y := raster.Min.Y; y < raster.Max.Y; y++ {
		for x := raster.Min.X; x < raster.Max.X; x++ {
			n := 0
			for _, dy := range []float64{.25, .75} {
				for _, dx := range []float64{.25, .75} {
					if inside((float64(x-r.Min.X)+dx)/float64(r.Dx()), (float64(y-r.Min.Y)+dy)/float64(r.Dy())) {
						n++
					}
				}
			}
			blend(dst, x, y, ink, float64(n)/4)
		}
	}
}
