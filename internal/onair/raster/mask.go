package raster

import (
	"image"
	"image/draw"
	"math"
	"sort"
)

func contourBounds(cs []contour, m matrix, limit image.Rectangle) image.Rectangle {
	var e extent
	for _, c := range cs {
		for _, p := range c.p {
			e.add(m.point(p))
		}
	}
	return e.bounds(limit)
}

func (r *render) mask(cs []contour, m matrix, rule string, bounds image.Rectangle) *image.Alpha {
	if rule == "evenodd" {
		mask := r.scratch.alpha(bounds)
		evenOddMask(mask, cs, m)
		return mask
	}
	// Keep the vector rasterizer in frame coordinates. Its arithmetic changes
	// with canvas size, and translating vertices can also change coverage.
	mask := &image.Alpha{Pix: r.scratch.takeDirty(r.w * r.h), Stride: r.w, Rect: image.Rect(0, 0, r.w, r.h)}
	z := &r.scratch.vector
	z.Reset(r.w, r.h)
	z.DrawOp = draw.Src
	for _, c := range cs {
		if len(c.p) == 0 {
			continue
		}
		p := m.point(c.p[0])
		z.MoveTo(float32(p.x), float32(p.y))
		for _, q := range c.p[1:] {
			p = m.point(q)
			z.LineTo(float32(p.x), float32(p.y))
		}
		z.ClosePath()
	}
	z.Draw(mask, mask.Bounds(), image.Opaque, image.Point{})
	return mask
}

func evenOddMask(mask *image.Alpha, cs []contour, m matrix) {
	type edge struct{ a, b point }
	var edges []edge
	for _, c := range cs {
		for j, p := range c.p {
			a, b := m.point(p), m.point(c.p[(j+1)%len(c.p)])
			if a.y != b.y {
				edges = append(edges, edge{a, b})
			}
		}
	}
	bounds := mask.Rect
	coverage := make([]float64, bounds.Dx())
	xs := make([]float64, 0, len(edges))
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		clear(coverage)
		for sub := 0; sub < 4; sub++ {
			scan := float64(y) + (float64(sub)+.5)/4
			xs = xs[:0]
			for _, e := range edges {
				a, b := e.a, e.b
				if (a.y <= scan && b.y > scan) || (b.y <= scan && a.y > scan) {
					xs = append(xs, a.x+(scan-a.y)*(b.x-a.x)/(b.y-a.y))
				}
			}
			sort.Float64s(xs)
			for j := 0; j+1 < len(xs); j += 2 {
				a, b := max(float64(bounds.Min.X), xs[j]), min(float64(bounds.Max.X), xs[j+1])
				for x := int(a); x < int(math.Ceil(b)); x++ {
					coverage[x-bounds.Min.X] += max(0, min(b, float64(x+1))-max(a, float64(x))) / 4
				}
			}
		}
		for x, v := range coverage {
			mask.Pix[(y-bounds.Min.Y)*mask.Stride+x] = uint8(min(255, v*255+.5))
		}
	}
}
