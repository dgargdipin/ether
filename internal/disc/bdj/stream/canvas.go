package stream

import (
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

const (
	defaultCanvasWidth  = 1920
	defaultCanvasHeight = 1080
	maxCanvasDim        = 4096
	numOverlayPlanes    = 2 // 0 = PG, 1 = IG / BD-J
)

type dirtyBox struct {
	set            bool
	x0, y0, x1, y1 int // half-open [x0, x1) x [y0, y1)
}

func (d *dirtyBox) expand(x, y, w, h int) {
	if w <= 0 || h <= 0 {
		return
	}
	if !d.set {
		d.set = true
		d.x0, d.y0 = x, y
		d.x1, d.y1 = x+w, y+h
		return
	}
	if x < d.x0 {
		d.x0 = x
	}
	if y < d.y0 {
		d.y0 = y
	}
	if x+w > d.x1 {
		d.x1 = x + w
	}
	if y+h > d.y1 {
		d.y1 = y + h
	}
}

func (d *dirtyBox) reset() {
	d.set = false
	d.x0, d.y0, d.x1, d.y1 = 0, 0, 0, 0
}

type overlayPlane struct {
	width, height int
	back          []byte // straight RGBA (width * height * 4)
	front         []byte // straight RGBA (width * height * 4)
	dirty         dirtyBox
	active        bool // initialized and not closed
	visible       bool // front buffer contains at least one non-transparent pixel
	frontSized    bool // front buffer matches width x height
}

// Canvas maintains double-buffered BD-J overlay planes (PG=0, IG/BD-J=1) in
// straight RGBA pixel format and tracks dirty rects, visibility, and flush
// generations for the compositor pipeline.
type Canvas struct {
	mu           sync.Mutex
	width        int
	height       int
	planes       [numOverlayPlanes]overlayPlane
	generation   uint64
	lastInputSeq uint64
	lastFlushAt  time.Time
	lastPTS      int64
	onChange     func(gen uint64, visible bool, inputSeq uint64, flushedAt time.Time)
}

// NewCanvas allocates a Canvas with the given initial dimensions (defaulting
// to 1920x1080 Blu-ray HD coordinates when non-positive).
func NewCanvas(width, height int) *Canvas {
	if width <= 0 || height <= 0 {
		width, height = defaultCanvasWidth, defaultCanvasHeight
	}
	if width > maxCanvasDim {
		width = maxCanvasDim
	}
	if height > maxCanvasDim {
		height = maxCanvasDim
	}
	return &Canvas{
		width:   width,
		height:  height,
		lastPTS: -1,
	}
}

// SetOnChange registers a callback invoked (outside the lock) whenever a plane
// is flushed or closed.
func (c *Canvas) SetOnChange(fn func(gen uint64, visible bool, inputSeq uint64, flushedAt time.Time)) {
	c.mu.Lock()
	c.onChange = fn
	c.mu.Unlock()
}

// Dimensions returns the current canvas width and height in disc coordinates.
func (c *Canvas) Dimensions() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.width, c.height
}

func (c *Canvas) interactiveVisible() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.planes[1].active && c.planes[1].visible
}

// Visible reports whether any active plane currently has non-transparent pixels
// in its flushed front buffer.
func (c *Canvas) Visible() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.visibleLocked()
}

func (c *Canvas) visibleLocked() bool {
	for i := range c.planes {
		if c.planes[i].active && c.planes[i].visible {
			return true
		}
	}
	return false
}

// Apply processes one OverlayUpdate from the BD-J sidecar. It returns whether
// the visible front buffer changed (on OverlayFlush or OverlayClose) and the
// resulting visibility state.
func (c *Canvas) Apply(upd OverlayUpdate) (changed bool, visible bool, err error) {
	if int(upd.Plane) >= numOverlayPlanes {
		return false, false, fmt.Errorf("bdj/stream: invalid overlay plane %d", upd.Plane)
	}

	now := upd.ProducedAt
	if now.IsZero() {
		now = time.Now()
	}

	c.mu.Lock()
	p := &c.planes[upd.Plane]

	switch upd.Cmd {
	case OverlayInit:
		w, h := upd.CanvasWidth, upd.CanvasHeight
		if w <= 0 {
			w = c.width
		}
		if h <= 0 {
			h = c.height
		}
		if w <= 0 || h <= 0 || w > maxCanvasDim || h > maxCanvasDim {
			c.mu.Unlock()
			return false, false, fmt.Errorf("bdj/stream: invalid overlay canvas size %dx%d", w, h)
		}
		bufLen := w * h * 4
		p.width, p.height = w, h
		p.back = make([]byte, bufLen)
		p.front = make([]byte, bufLen)
		p.frontSized = true
		p.active = true
		p.visible = false
		p.dirty.reset()
		// Adopt the BD-J graphics plane (plane 1) dimensions as canonical canvas size,
		// or plane 0 if plane 1 isn't active yet.
		if upd.Plane == 1 || !c.planes[1].active {
			c.width, c.height = w, h
		}
		if upd.PTS >= 0 {
			c.lastPTS = upd.PTS
		}
		vis := c.visibleLocked()
		c.mu.Unlock()
		return false, vis, nil

	case OverlayDraw:
		if !p.active {
			// Auto-initialize plane if sidecar sends Draw before Init.
			w, h := upd.CanvasWidth, upd.CanvasHeight
			if w <= 0 {
				w = c.width
			}
			if h <= 0 {
				h = c.height
			}
			if w <= 0 || h <= 0 || w > maxCanvasDim || h > maxCanvasDim {
				c.mu.Unlock()
				return false, false, fmt.Errorf("bdj/stream: invalid overlay size %dx%d", w, h)
			}
			bufLen := w * h * 4
			p.width, p.height = w, h
			p.back = make([]byte, bufLen)
			p.front = make([]byte, bufLen)
			p.frontSized = true
			p.active = true
		}
		if err := blitRect(p.back, p.width, p.height, upd); err != nil {
			c.mu.Unlock()
			return false, false, err
		}
		rx, ry, rw, rh := clipRect(upd.Rect, p.width, p.height)
		if rw > 0 && rh > 0 {
			p.dirty.expand(rx, ry, rw, rh)
		}
		if upd.PTS >= 0 {
			c.lastPTS = upd.PTS
		}
		if upd.InputSeq > c.lastInputSeq {
			c.lastInputSeq = upd.InputSeq
		}
		vis := c.visibleLocked()
		c.mu.Unlock()
		return false, vis, nil

	case OverlayClear:
		if !p.active {
			vis := c.visibleLocked()
			c.mu.Unlock()
			return false, vis, nil
		}
		r := upd.Rect
		if r.Width <= 0 || r.Height <= 0 {
			clear(p.back)
			p.dirty.expand(0, 0, p.width, p.height)
		} else {
			rx, ry, rw, rh := clipRect(r, p.width, p.height)
			if rw > 0 && rh > 0 {
				clearRect(p.back, p.width, rx, ry, rw, rh)
				p.dirty.expand(rx, ry, rw, rh)
			}
		}
		if upd.PTS >= 0 {
			c.lastPTS = upd.PTS
		}
		if upd.InputSeq > c.lastInputSeq {
			c.lastInputSeq = upd.InputSeq
		}
		vis := c.visibleLocked()
		c.mu.Unlock()
		return false, vis, nil

	case OverlayFlush:
		if p.active {
			if !p.frontSized || len(p.front) != len(p.back) {
				p.front = make([]byte, len(p.back))
				copy(p.front, p.back)
				p.frontSized = true
			} else if p.dirty.set {
				copyDirtyRect(p.front, p.back, p.width, p.dirty)
			}
			p.dirty.reset()
			p.visible = hasNonZeroAlpha(p.front)
		}
		if upd.PTS >= 0 {
			c.lastPTS = upd.PTS
		}
		if upd.InputSeq > c.lastInputSeq {
			c.lastInputSeq = upd.InputSeq
		}
		c.generation++
		c.lastFlushAt = now
		gen := c.generation
		vis := c.visibleLocked()
		inSeq := c.lastInputSeq
		cb := c.onChange
		c.mu.Unlock()
		if cb != nil {
			cb(gen, vis, inSeq, now)
		}
		return true, vis, nil

	case OverlayClose:
		if p.active {
			clear(p.back)
			clear(p.front)
			p.dirty.reset()
			p.active = false
			p.visible = false
		}
		if upd.PTS >= 0 {
			c.lastPTS = upd.PTS
		}
		if upd.InputSeq > c.lastInputSeq {
			c.lastInputSeq = upd.InputSeq
		}
		c.generation++
		c.lastFlushAt = now
		gen := c.generation
		vis := c.visibleLocked()
		inSeq := c.lastInputSeq
		cb := c.onChange
		c.mu.Unlock()
		if cb != nil {
			cb(gen, vis, inSeq, now)
		}
		return true, vis, nil

	default:
		c.mu.Unlock()
		return false, false, fmt.Errorf("bdj/stream: unknown overlay cmd %d", upd.Cmd)
	}
}

// CanvasSnapshot captures a composited RGBA frame from all visible planes.
type CanvasSnapshot struct {
	Width      int
	Height     int
	Generation uint64
	Visible    bool
	InputSeq   uint64
	FlushedAt  time.Time
	Pixels     []byte // straight RGBA, Width * Height * 4 bytes
}

// Snapshot copies the composited visible overlay planes into dst (reusing its
// backing array when large enough). If premultBlack is true, straight RGBA is
// alpha-blended onto solid opaque black (for render-only mode with no video).
func (c *Canvas) Snapshot(dst []byte, premultBlack bool) CanvasSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	w, h := c.width, c.height
	need := w * h * 4
	if cap(dst) < need {
		dst = make([]byte, need)
	} else {
		dst = dst[:need]
	}

	p0 := &c.planes[0]
	p1 := &c.planes[1]
	p0Vis := p0.active && p0.visible && p0.width == w && p0.height == h
	p1Vis := p1.active && p1.visible && p1.width == w && p1.height == h

	switch {
	case !p0Vis && !p1Vis:
		if premultBlack {
			fillOpaqueBlack(dst)
		} else {
			clear(dst)
		}
	case p0Vis && !p1Vis:
		if premultBlack {
			blendOverBlack(dst, p0.front)
		} else {
			copy(dst, p0.front)
		}
	case !p0Vis && p1Vis:
		if premultBlack {
			blendOverBlack(dst, p1.front)
		} else {
			copy(dst, p1.front)
		}
	default:
		// Both PG (plane 0) and IG/BD-J (plane 1) visible: composite plane 1 over plane 0.
		if premultBlack {
			blendOverBlack(dst, p0.front)
			blendSourceOverOpaque(dst, p1.front)
		} else {
			copy(dst, p0.front)
			blendSourceOver(dst, p1.front)
		}
	}

	return CanvasSnapshot{
		Width:      w,
		Height:     h,
		Generation: c.generation,
		Visible:    p0Vis || p1Vis,
		InputSeq:   c.lastInputSeq,
		FlushedAt:  c.lastFlushAt,
		Pixels:     dst,
	}
}

func clipRect(r disc.Rect, canvasW, canvasH int) (x, y, w, h int) {
	if r.Width <= 0 || r.Height <= 0 {
		return 0, 0, 0, 0
	}
	x0 := r.X
	y0 := r.Y
	x1 := r.X + r.Width
	y1 := r.Y + r.Height
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 > canvasW {
		x1 = canvasW
	}
	if y1 > canvasH {
		y1 = canvasH
	}
	if x1 <= x0 || y1 <= y0 {
		return 0, 0, 0, 0
	}
	return x0, y0, x1 - x0, y1 - y0
}

func blitRect(dst []byte, canvasW, canvasH int, upd OverlayUpdate) error {
	if upd.Rect.Width <= 0 || upd.Rect.Height <= 0 {
		return nil
	}
	stride := upd.Stride
	if stride == 0 {
		stride = upd.Rect.Width * 4
	}
	if stride < upd.Rect.Width*4 {
		return fmt.Errorf("bdj/stream: stride %d smaller than rect width*4 (%d)", stride, upd.Rect.Width*4)
	}
	needBytes := (upd.Rect.Height-1)*stride + upd.Rect.Width*4
	if len(upd.Pixels) < needBytes {
		return fmt.Errorf("bdj/stream: pixel buffer too short: have %d, need %d", len(upd.Pixels), needBytes)
	}

	rx, ry, rw, rh := clipRect(upd.Rect, canvasW, canvasH)
	if rw <= 0 || rh <= 0 {
		return nil
	}
	srcOffX := rx - upd.Rect.X
	srcOffY := ry - upd.Rect.Y
	dstStride := canvasW * 4

	for row := 0; row < rh; row++ {
		srcRow := upd.Pixels[(srcOffY+row)*stride+srcOffX*4:]
		dstRow := dst[(ry+row)*dstStride+rx*4:]

		if upd.Format == PixelFormatRGBA && !upd.Premultiplied {
			copy(dstRow[:rw*4], srcRow[:rw*4])
			continue
		}

		for col := 0; col < rw; col++ {
			si := col * 4
			di := col * 4
			var r, g, b, a byte
			switch upd.Format {
			case PixelFormatBGRA:
				b, g, r, a = srcRow[si], srcRow[si+1], srcRow[si+2], srcRow[si+3]
			case PixelFormatRGBA:
				r, g, b, a = srcRow[si], srcRow[si+1], srcRow[si+2], srcRow[si+3]
			case PixelFormatARGB:
				a, r, g, b = srcRow[si], srcRow[si+1], srcRow[si+2], srcRow[si+3]
			default:
				return fmt.Errorf("bdj/stream: unsupported pixel format %d", upd.Format)
			}
			if upd.Premultiplied && a > 0 && a < 255 {
				// Un-premultiply to straight RGBA for uniform compositing.
				ai := uint32(a)
				r = byte(min(uint32(r)*255/ai, 255))
				g = byte(min(uint32(g)*255/ai, 255))
				b = byte(min(uint32(b)*255/ai, 255))
			} else if upd.Premultiplied && a == 0 {
				r, g, b = 0, 0, 0
			}
			dstRow[di] = r
			dstRow[di+1] = g
			dstRow[di+2] = b
			dstRow[di+3] = a
		}
	}
	return nil
}

func clearRect(buf []byte, canvasW, x, y, w, h int) {
	stride := canvasW * 4
	rowBytes := w * 4
	for row := 0; row < h; row++ {
		off := (y+row)*stride + x*4
		clear(buf[off : off+rowBytes])
	}
}

func copyDirtyRect(dst, src []byte, canvasW int, d dirtyBox) {
	stride := canvasW * 4
	rowBytes := (d.x1 - d.x0) * 4
	for y := d.y0; y < d.y1; y++ {
		off := y*stride + d.x0*4
		copy(dst[off:off+rowBytes], src[off:off+rowBytes])
	}
}

func hasNonZeroAlpha(rgba []byte) bool {
	for i := 3; i < len(rgba); i += 4 {
		if rgba[i] != 0 {
			return true
		}
	}
	return false
}

func fillOpaqueBlack(dst []byte) {
	clear(dst)
	for i := 3; i < len(dst); i += 4 {
		dst[i] = 255
	}
}

func blendOverBlack(dst, src []byte) {
	for i := 0; i < len(src); i += 4 {
		a := uint32(src[i+3])
		switch a {
		case 0:
			dst[i], dst[i+1], dst[i+2], dst[i+3] = 0, 0, 0, 255
		case 255:
			dst[i], dst[i+1], dst[i+2], dst[i+3] = src[i], src[i+1], src[i+2], 255
		default:
			dst[i] = byte((uint32(src[i])*a + 127) / 255)
			dst[i+1] = byte((uint32(src[i+1])*a + 127) / 255)
			dst[i+2] = byte((uint32(src[i+2])*a + 127) / 255)
			dst[i+3] = 255
		}
	}
}

func blendSourceOverOpaque(dst, src []byte) {
	for i := 0; i < len(src); i += 4 {
		a := uint32(src[i+3])
		if a == 0 {
			continue
		}
		if a == 255 {
			dst[i], dst[i+1], dst[i+2], dst[i+3] = src[i], src[i+1], src[i+2], 255
			continue
		}
		inv := 255 - a
		dst[i] = byte((uint32(src[i])*a + uint32(dst[i])*inv + 127) / 255)
		dst[i+1] = byte((uint32(src[i+1])*a + uint32(dst[i+1])*inv + 127) / 255)
		dst[i+2] = byte((uint32(src[i+2])*a + uint32(dst[i+2])*inv + 127) / 255)
		dst[i+3] = 255
	}
}

// blendSourceOver composites straight-RGBA src over straight-RGBA dst in place.
func blendSourceOver(dst, src []byte) {
	for i := 0; i < len(src); i += 4 {
		sa := uint32(src[i+3])
		if sa == 0 {
			continue
		}
		if sa == 255 {
			dst[i], dst[i+1], dst[i+2], dst[i+3] = src[i], src[i+1], src[i+2], 255
			continue
		}
		da := uint32(dst[i+3])
		if da == 0 {
			dst[i], dst[i+1], dst[i+2], dst[i+3] = src[i], src[i+1], src[i+2], byte(sa)
			continue
		}
		invSA := 255 - sa
		outA := sa + (da*invSA+127)/255
		if outA == 0 {
			dst[i], dst[i+1], dst[i+2], dst[i+3] = 0, 0, 0, 0
			continue
		}
		dstWeight := (da * invSA)
		dst[i] = byte((uint32(src[i])*sa*255 + uint32(dst[i])*dstWeight + outA*127) / (outA * 255))
		dst[i+1] = byte((uint32(src[i+1])*sa*255 + uint32(dst[i+1])*dstWeight + outA*127) / (outA * 255))
		dst[i+2] = byte((uint32(src[i+2])*sa*255 + uint32(dst[i+2])*dstWeight + outA*127) / (outA * 255))
		dst[i+3] = byte(min(outA, 255))
	}
}
