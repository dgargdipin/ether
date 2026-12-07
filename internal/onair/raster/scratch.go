package raster

import (
	"image"
	"image/draw"
	"math"

	"golang.org/x/image/vector"
)

// A Sequence reuses scratch under its frame lock. Returned frames and cached
// plates never reference these buffers.
type scratch struct {
	free   [][]byte
	vector vector.Rasterizer
}

func (s *scratch) take(n int) []byte {
	buf := s.takeDirty(n)
	clear(buf)
	return buf
}

func (s *scratch) takeDirty(n int) []byte {
	best := -1
	for i, buf := range s.free {
		if cap(buf) >= n && (best < 0 || cap(buf) < cap(s.free[best])) {
			best = i
		}
	}
	if best < 0 {
		return make([]byte, n)
	}
	buf := s.free[best][:n]
	last := len(s.free) - 1
	s.free[best] = s.free[last]
	s.free[last] = nil
	s.free = s.free[:last]
	return buf
}

func (s *scratch) release(buf []byte) {
	if cap(buf) == 0 {
		return
	}
	// Retain a small set of buffers even when one frame has many nested groups.
	const maxBuffers = 8
	if len(s.free) < maxBuffers {
		s.free = append(s.free, buf)
		return
	}
	smallest := 0
	for i := range s.free {
		if cap(s.free[i]) < cap(s.free[smallest]) {
			smallest = i
		}
	}
	if cap(buf) > cap(s.free[smallest]) {
		s.free[smallest] = buf
	}
}

func (s *scratch) rgba(rect image.Rectangle) *image.RGBA {
	return &image.RGBA{Pix: s.take(4 * rect.Dx() * rect.Dy()), Stride: 4 * rect.Dx(), Rect: rect}
}

func (s *scratch) alpha(rect image.Rectangle) *image.Alpha {
	return &image.Alpha{Pix: s.take(rect.Dx() * rect.Dy()), Stride: rect.Dx(), Rect: rect}
}

// Isolated groups grow to the union of the regions their children draw into.
// The logical limit remains the frame so child effects see the same edges.
type surface struct {
	dst   *image.RGBA
	limit image.Rectangle
}

func (s *surface) include(pool *scratch, rect image.Rectangle) *image.RGBA {
	rect = rect.Intersect(s.limit)
	if !rect.In(s.dst.Rect) {
		next := pool.rgba(s.dst.Rect.Union(rect))
		draw.Draw(next, s.dst.Rect, s.dst, s.dst.Rect.Min, draw.Src)
		pool.release(s.dst.Pix)
		s.dst = next
	}
	return s.dst
}

type extent struct {
	min, max point
	set      bool
}

func (e *extent) add(p point) {
	if !e.set {
		e.min, e.max, e.set = p, p, true
		return
	}
	e.min = point{min(e.min.x, p.x), min(e.min.y, p.y)}
	e.max = point{max(e.max.x, p.x), max(e.max.y, p.y)}
}

func (e extent) bounds(limit image.Rectangle) image.Rectangle {
	if !e.set {
		return image.Rectangle{}
	}
	if math.IsNaN(e.min.x + e.min.y + e.max.x + e.max.y) {
		return limit
	}
	// Allow for sample centers, vector coverage and rounding at the edges.
	return image.Rectangle{Min: image.Pt(
		int(max(float64(limit.Min.X), min(float64(limit.Max.X), math.Floor(e.min.x)-1))),
		int(max(float64(limit.Min.Y), min(float64(limit.Max.Y), math.Floor(e.min.y)-1))),
	), Max: image.Pt(
		int(max(float64(limit.Min.X), min(float64(limit.Max.X), math.Ceil(e.max.x)+1))),
		int(max(float64(limit.Min.Y), min(float64(limit.Max.Y), math.Ceil(e.max.y)+1))),
	)}.Intersect(limit)
}

func transformedBounds(m, inv matrix, x0, y0, x1, y1 float64, limit image.Rectangle) image.Rectangle {
	if inv == (matrix{}) {
		// A singular inverse historically samples the local origin everywhere.
		return limit
	}
	var e extent
	e.add(m.point(point{x0, y0}))
	e.add(m.point(point{x1, y0}))
	e.add(m.point(point{x0, y1}))
	e.add(m.point(point{x1, y1}))
	return e.bounds(limit)
}
