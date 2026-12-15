package raster

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"runtime"
	"sync"

	"github.com/braedonsaunders/ether/internal/onair/scene"
)

// parallelLines runs fn over disjoint [lo,hi) ranges of n lines. Pixel
// work in this file is per-line independent and exact: splitting lines
// across cores changes no output byte. Small frames stay on one goroutine.
// lineSlots bounds extra raster worker goroutines across every concurrent
// render (graphics masters, live moments, previews). Without a shared bound
// each call fanned out to eight workers and a watched channel's renders took
// most of the machine, starving its own frame clock.
var lineSlots = make(chan struct{}, max(1, runtime.NumCPU()/4-1))

func parallelLines(n int, fn func(lo, hi int)) {
	workers := min(runtime.GOMAXPROCS(0), max(2, runtime.NumCPU()/4))
	if workers <= 1 || n < 256 {
		fn(0, n)
		return
	}
	chunk := (n + workers - 1) / workers
	var wg sync.WaitGroup
	for lo := 0; lo < n; lo += chunk {
		hi := min(n, lo+chunk)
		select {
		case lineSlots <- struct{}{}:
			wg.Add(1)
			go func() {
				defer func() { <-lineSlots; wg.Done() }()
				fn(lo, hi)
			}()
		default:
			// No free slot: do this chunk on the calling goroutine.
			fn(lo, hi)
		}
	}
	wg.Wait()
}

// stroke expands a flattened path into consistently wound polygons.
func stroke(cs []contour, width float64, join, cap string) []contour {
	var out []contour
	r := width / 2
	if r <= 0 {
		return nil
	}
	circle := func(p point) {
		c := contour{closed: true}
		for j := 0; j < 24; j++ {
			a := -float64(j) * math.Pi / 12
			c.p = append(c.p, point{p.x + math.Cos(a)*r, p.y + math.Sin(a)*r})
		}
		out = append(out, c)
	}
	for _, c := range cs {
		n := len(c.p)
		if n < 2 {
			continue
		}
		segs := n - 1
		if c.closed {
			segs = n
		}
		for j := 0; j < segs; j++ {
			a, b := c.p[j], c.p[(j+1)%n]
			dx, dy := b.x-a.x, b.y-a.y
			length := math.Hypot(dx, dy)
			if length == 0 {
				continue
			}
			nx, ny := -dy/length*r, dx/length*r
			if cap == "square" && !c.closed {
				if j == 0 {
					a.x -= dx / length * r
					a.y -= dy / length * r
				}
				if j == segs-1 {
					b.x += dx / length * r
					b.y += dy / length * r
				}
			}
			out = append(out, contour{[]point{{a.x + nx, a.y + ny}, {b.x + nx, b.y + ny}, {b.x - nx, b.y - ny}, {a.x - nx, a.y - ny}}, true})
			if j > 0 || c.closed {
				p := c.p[(j+n-1)%n]
				ux, uy := a.x-p.x, a.y-p.y
				ul := math.Hypot(ux, uy)
				if ul > 0 {
					px, py := -uy/ul*r, ux/ul*r
					cross := ux*dy - uy*dx
					sign := 1.0
					if cross > 0 {
						sign = -1
					}
					p1, p2 := point{a.x + sign*px, a.y + sign*py}, point{a.x + sign*nx, a.y + sign*ny}
					if join == "round" {
						circle(a)
					} else {
						poly := []point{a, p2, p1}
						if join == "miter" || join == "" {
							den := ux*dy - uy*dx
							if math.Abs(den) > 1e-8 {
								tt := ((p2.x-p1.x)*dy - (p2.y-p1.y)*dx) / den
								mp := point{p1.x + tt*ux, p1.y + tt*uy}
								if math.Hypot(mp.x-a.x, mp.y-a.y) <= width*4 {
									poly = []point{a, p2, mp, p1}
								}
							}
						} // orient clockwise to match segments
						if area(poly) > 0 {
							reverse(poly)
						}
						out = append(out, contour{poly, true})
					}
				}
			}
		}
		if cap == "round" && !c.closed {
			circle(c.p[0])
			circle(c.p[n-1])
		}
	}
	return out
}
func area(p []point) float64 {
	a := 0.0
	for j := range p {
		q := p[(j+1)%len(p)]
		a += p[j].x*q.y - q.x*p[j].y
	}
	return a
}
func reverse(p []point) {
	for i, j := 0, len(p)-1; i < j; i, j = i+1, j-1 {
		p[i], p[j] = p[j], p[i]
	}
}

// box is one sliding-window pass (edge pixels replicate). The sums are
// integer and per line, so lines run in parallel with identical output.
func box(src, dst *image.RGBA, radius int, horizontal bool) {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	n := radius*2 + 1
	sp, dp := src.Pix, dst.Pix
	ss, ds := src.Stride, dst.Stride
	if horizontal {
		parallelLines(h, func(lo, hi int) {
			for y := lo; y < hi; y++ {
				row := y * ss
				out := y * ds
				var sum [4]int
				for j := -radius; j <= radius; j++ {
					p := row + max(0, min(w-1, j))*4
					for c := 0; c < 4; c++ {
						sum[c] += int(sp[p+c])
					}
				}
				for x := 0; x < w; x++ {
					p := out + x*4
					for c := 0; c < 4; c++ {
						dp[p+c] = uint8(sum[c] / n)
					}
					a := row + max(0, min(w-1, x-radius))*4
					b := row + max(0, min(w-1, x+radius+1))*4
					for c := 0; c < 4; c++ {
						sum[c] += int(sp[b+c]) - int(sp[a+c])
					}
				}
			}
		})
		return
	}
	parallelLines(w, func(lo, hi int) {
		for x := lo; x < hi; x++ {
			col := x * 4
			var sum [4]int
			for j := -radius; j <= radius; j++ {
				p := max(0, min(h-1, j))*ss + col
				for c := 0; c < 4; c++ {
					sum[c] += int(sp[p+c])
				}
			}
			for y := 0; y < h; y++ {
				p := y*ds + col
				for c := 0; c < 4; c++ {
					dp[p+c] = uint8(sum[c] / n)
				}
				a := max(0, min(h-1, y-radius))*ss + col
				b := max(0, min(h-1, y+radius+1))*ss + col
				for c := 0; c < 4; c++ {
					sum[c] += int(sp[b+c]) - int(sp[a+c])
				}
			}
		}
	})
}
func boxRadius(radius float64) int {
	return max(1, int(math.Round(radius*.57735)))
}

func blur(src *image.RGBA, radius float64) *image.RGBA {
	if radius <= 0 {
		return src
	}
	return blurWithScratch(&scratch{}, src, boxRadius(radius), src.Rect)
}

func blurWithScratch(pool *scratch, src *image.RGBA, radius int, bounds image.Rectangle) *image.RGBA {
	tmp := pool.rgba(bounds)
	dst := pool.rgba(bounds)
	draw.Draw(tmp, src.Rect, src, src.Rect.Min, draw.Src)
	for j := 0; j < 3; j++ {
		box(tmp, dst, radius, true)
		box(dst, tmp, radius, false)
	}
	pool.release(dst.Pix)
	return tmp
}

func (r *render) finish(dst *surface, src *image.RGBA, l scene.Layer, inv matrix, revealWidth, alpha, energy float64, clip *image.Alpha) {
	if src.Rect.Empty() {
		return
	}
	if wipe := l.Reveal; wipe != nil {
		u := scene.Ease(wipe.Ease, (r.t-wipe.From)/(wipe.To-wipe.From), energy)
		if wipe.Out {
			u = 1 - u
		}
		if wipe.Wipe == "rtl" {
			reveal(src, inv, revealWidth*(1-u), true)
		} else {
			reveal(src, inv, revealWidth*u, false)
		}
	}
	r.behaviours(src, l)
	// Each of the three box passes grows support by one radius. Keep
	// the original frame edge wherever the filter would replicate it.
	if l.Blur > 0 {
		radius := boxRadius(l.Blur * float64(r.w) / 1920)
		src = blurWithScratch(r.scratch, src, radius, src.Rect.Inset(-3*radius).Intersect(dst.limit))
		defer r.scratch.release(src.Pix)
	}
	if l.Glow > 0 {
		radius := boxRadius(l.Glow * float64(r.w) / 1920)
		gl := blurWithScratch(r.scratch, src, radius, src.Rect.Inset(-3*radius).Intersect(dst.limit))
		// The authored clip bounds both the filtered glow and the main layer.
		composite(dst.include(r.scratch, clippedBounds(gl.Rect, clip)), gl, alpha, clip, "screen")
		r.scratch.release(gl.Pix)
	}
	composite(dst.include(r.scratch, clippedBounds(src.Rect, clip)), src, alpha, clip, l.Blend)
}

func clippedBounds(bounds image.Rectangle, clip *image.Alpha) image.Rectangle {
	if clip != nil {
		return bounds.Intersect(clip.Rect)
	}
	return bounds
}

func composite(dst, src *image.RGBA, alpha float64, clip *image.Alpha, mode string) {
	alpha = max(0, min(1, alpha))
	bounds := clippedBounds(dst.Rect.Intersect(src.Rect), clip)
	if bounds.Empty() || alpha == 0 {
		return
	}
	parallelLines(bounds.Dy(), func(lo, hi int) {
		compositeRows(dst, src, alpha, clip, mode, bounds, lo, hi)
	})
}

func compositeRows(dst, src *image.RGBA, alpha float64, clip *image.Alpha, mode string, bounds image.Rectangle, lo, hi int) {
	for y := bounds.Min.Y + lo; y < bounds.Min.Y+hi; y++ {
		sp := src.Pix[src.PixOffset(bounds.Min.X, y):][:bounds.Dx()*4]
		dp := dst.Pix[dst.PixOffset(bounds.Min.X, y):][:bounds.Dx()*4]
		var cp []byte
		if clip != nil {
			cp = clip.Pix[clip.PixOffset(bounds.Min.X, y):][:bounds.Dx()]
		}
		for i := 0; i < len(sp); i += 4 {
			op := alpha
			if cp != nil {
				op *= float64(cp[i/4]) / 255
			}
			compositePixel(dp[i:][:4], color.RGBA{R: sp[i], G: sp[i+1], B: sp[i+2], A: sp[i+3]}, op, mode)
		}
	}
}

func compositePixel(dst []byte, src color.RGBA, opacity float64, mode string) {
	if src.A == 0 || opacity == 0 {
		return
	}
	blend := mode != "" && mode != "normal"
	if opacity == 1 && (dst[3] == 0 || src.A == 255 && !blend) {
		dst[0], dst[1], dst[2], dst[3] = src.R, src.G, src.B, src.A
		return
	}
	sa := float64(src.A) / 255 * opacity
	da := float64(dst[3]) / 255
	for c, channel := range [3]uint8{src.R, src.G, src.B} {
		s := float64(channel) / 255 * opacity
		d := float64(dst[c]) / 255
		v := s + d*(1-sa)
		if blend && da > 0 {
			b := blendChannel(mode, s/sa, d/da)
			v = s*(1-da) + d*(1-sa) + sa*da*b
		}
		dst[c] = uint8(max(0, min(255, v*255+.5)))
	}
	dst[3] = uint8((sa+da*(1-sa))*255 + .5)
}

// blendChannel works on straight RGB in [0, 1], with backdrop as the base.
func blendChannel(mode string, src, backdrop float64) float64 {
	switch mode {
	case "multiply":
		return src * backdrop
	case "screen":
		return src + backdrop - src*backdrop
	case "overlay":
		if backdrop <= .5 {
			return 2 * src * backdrop
		}
		return 1 - 2*(1-src)*(1-backdrop)
	default:
		return src
	}
}

func (r *render) post(dst *image.RGBA, effects []scene.Effect) {
	for _, e := range effects {
		amount := r.n(e.Amount, 0)
		seed := e.Seed + uint32(r.b.Number("seed", 7))
		frame := int(r.t * 24)
		flicker := 1.0
		if e.Type == "flicker" {
			flicker -= amount * random(seed, frame)
		}
		parallelLines(r.h, func(lo, hi int) {
			for y := lo; y < hi; y++ {
				rowFactor := flicker
				if e.Type == "scanlines" && y%3 == 0 {
					rowFactor = 1 - amount
				}
				dy := (float64(y)/float64(r.h) - .5) * 1.4
				for x := 0; x < r.w; x++ {
					i := y*dst.Stride + x*4
					v := rowFactor
					offset := 0.0
					switch e.Type {
					case "grain":
						offset = (random(seed, x+y*r.w+frame*100003) - .5) * min(amount, 1) * 24
					case "vignette":
						dx := (float64(x)/float64(r.w) - .5) * 1.4
						v = 1 - amount*min(1, dx*dx+dy*dy)
					}
					for c := 0; c < 3; c++ {
						dst.Pix[i+c] = uint8(max(0, min(float64(dst.Pix[i+3]), float64(dst.Pix[i+c])*v+offset)))
					}
				}
			}
		})
	}
}
func bilinear(at func(int, int) color.RGBA, bounds image.Rectangle, x, y float64) color.RGBA {
	// The caller checks coverage in edge coordinates. Bilinear interpolation
	// is centered on texels and extends the border texels within that coverage.
	x = max(float64(bounds.Min.X), min(float64(bounds.Max.X-1), x-.5))
	y = max(float64(bounds.Min.Y), min(float64(bounds.Max.Y-1), y-.5))
	ix, iy := int(math.Floor(x)), int(math.Floor(y))
	fx, fy := x-float64(ix), y-float64(iy)
	topLeft := at(ix, iy)
	if fx == 0 && fy == 0 {
		return topLeft
	}
	nextX, nextY := min(ix+1, bounds.Max.X-1), min(iy+1, bounds.Max.Y-1)
	topRight := at(nextX, iy)
	bottomLeft := at(ix, nextY)
	bottomRight := at(nextX, nextY)
	channel := func(a, b, c, d uint8) uint8 {
		top := float64(a) + (float64(b)-float64(a))*fx
		bottom := float64(c) + (float64(d)-float64(c))*fx
		return uint8(top + (bottom-top)*fy + .5)
	}
	return color.RGBA{
		R: channel(topLeft.R, topRight.R, bottomLeft.R, bottomRight.R),
		G: channel(topLeft.G, topRight.G, bottomLeft.G, bottomRight.G),
		B: channel(topLeft.B, topRight.B, bottomLeft.B, bottomRight.B),
		A: channel(topLeft.A, topRight.A, bottomLeft.A, bottomRight.A),
	}
}
func (r *render) sample(dst *image.RGBA, l scene.Layer, inv matrix, w, h float64) {
	src := r.b.Assets[r.s(l.Src)]
	if src == nil {
		return
	}
	b := src.Bounds()
	if b.Empty() {
		return
	}
	scale := min(w/float64(b.Dx()), h/float64(b.Dy()))
	if l.Fit != "contain" {
		scale = max(w/float64(b.Dx()), h/float64(b.Dy()))
	}
	at := rgbaSampler(src)
	cx := float64(b.Min.X) + float64(b.Dx())/2
	cy := float64(b.Min.Y) + float64(b.Dy())/2
	tintMode := l.TintBlend
	if tintMode == "" {
		tintMode = "multiply" // The default for scenes saved without a mode.
	}
	tinted := l.Tint != nil || tintMode == "silhouette"
	tint := rgba(r.s(l.Tint))
	for y := dst.Rect.Min.Y; y < dst.Rect.Max.Y; y++ {
		for x := dst.Rect.Min.X; x < dst.Rect.Max.X; x++ {
			p := inv.point(point{float64(x) + .5, float64(y) + .5})
			if p.x < 0 || p.x >= w || p.y < 0 || p.y >= h {
				continue
			}
			xx, yy := (p.x-w/2)/scale+cx, (p.y-h/2)/scale+cy
			if xx < float64(b.Min.X) || xx >= float64(b.Max.X) || yy < float64(b.Min.Y) || yy >= float64(b.Max.Y) {
				continue
			}
			c := bilinear(at, b, xx, yy)
			if tinted {
				c = tintSample(c, tint, tintMode)
			}
			dst.SetRGBA(x, y, c)
		}
	}
}

// Tint only the sampled artwork's RGB. Its coverage stays available for the
// layer compositor, including transparent pixels and interpolated edges.
func tintSample(sample, tint color.RGBA, mode string) color.RGBA {
	if sample.A == 0 || tint.A == 0 {
		return sample
	}
	a := float64(sample.A)
	strength := float64(tint.A) / 255
	channel := func(base, shade uint8) uint8 {
		rgb := float64(base) / a
		blended := blendChannel(mode, float64(shade)/float64(tint.A), rgb)
		return uint8((rgb+(blended-rgb)*strength)*a + .5)
	}
	return color.RGBA{
		R: channel(sample.R, tint.R),
		G: channel(sample.G, tint.G),
		B: channel(sample.B, tint.B),
		A: sample.A,
	}
}

func rgbaSampler(src image.Image) func(int, int) color.RGBA {
	switch im := src.(type) {
	case *image.RGBA:
		return im.RGBAAt
	case *image.NRGBA:
		return func(x, y int) color.RGBA {
			r, g, b, a := im.NRGBAAt(x, y).RGBA()
			return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: uint8(a >> 8)}
		}
	default:
		return func(x, y int) color.RGBA {
			return color.RGBAModel.Convert(src.At(x, y)).(color.RGBA)
		}
	}
}

// Pixel behaviours operate on premultiplied channels and preserve the alpha mask.
func (r *render) behaviours(src *image.RGBA, l scene.Layer) {
	for _, b := range l.Behave {
		if p := b.Glint; p != nil {
			speed := p.Speed
			if speed == 0 {
				speed = 1
			}
			center := math.Mod(max(0, r.t-p.Start)*speed*.3, 1.5) - .25
			amount := p.Amplitude
			if amount == 0 {
				amount = .5
			}
			for y := src.Rect.Min.Y; y < src.Rect.Max.Y; y++ {
				for x := src.Rect.Min.X; x < src.Rect.Max.X; x++ {
					i := src.PixOffset(x, y)
					k := max(0, 1-math.Abs(float64(x)/float64(r.w)+float64(y)/float64(r.h)*.2-center)/.06) * amount
					for c := 0; c < 3; c++ {
						src.Pix[i+c] = uint8(float64(src.Pix[i+c]) + (float64(src.Pix[i+3])-float64(src.Pix[i+c]))*min(1, k))
					}
				}
			}
		}
		if p := b.Chroma; p != nil {
			amp := p.Amplitude
			if amp == 0 {
				amp = 3
			}
			dx := int(math.Round(math.Sin((r.t-p.Start)*max(1, p.Speed)*6.28) * amp * float64(r.w) / 1920))
			copyPixels := r.scratch.take(len(src.Pix))
			copy(copyPixels, src.Pix)
			for y := src.Rect.Min.Y; y < src.Rect.Max.Y; y++ {
				for x := src.Rect.Min.X; x < src.Rect.Max.X; x++ {
					i := src.PixOffset(x, y)
					for _, c := range []int{0, 2} {
						xx := x + dx
						if c == 2 {
							xx = x - dx
						}
						if xx >= 0 && xx < r.w {
							value := uint8(0)
							if xx >= src.Rect.Min.X && xx < src.Rect.Max.X {
								value = copyPixels[src.PixOffset(xx, y)+c]
							}
							src.Pix[i+c] = min(src.Pix[i+3], value)
						}
					}
				}
			}
			r.scratch.release(copyPixels)
		}
	}
}
