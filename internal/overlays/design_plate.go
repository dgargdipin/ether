package overlays

import (
	"errors"
	"image"
	"image/color"
	"math"
	"strings"
)

// Plate is the body behind a label: frosted glass, or black with an
// optional metal edge.
type Plate struct {
	Style string `json:"style"` // frosted | black | silver | gold
	Glass *Glass `json:"glass,omitempty"`
}

var plateStyles = map[string]bool{"frosted": true, "black": true, "silver": true, "gold": true}

func normalizePlate(p *Plate, glassOpacity float64) {
	if p.Style = strings.ToLower(strings.TrimSpace(p.Style)); p.Style == "" {
		p.Style = "frosted"
	}
	if p.Style == "frosted" {
		p.Glass = normalizeGlass(p.Glass, glassOpacity)
	}
}

func validatePlate(p *Plate) error {
	if !plateStyles[p.Style] {
		return errors.New("plate style is not valid")
	}
	return validateGlass(p.Glass)
}

var (
	plateGold   = color.NRGBA{212, 175, 55, 255}
	plateSilver = color.NRGBA{210, 210, 218, 255}
	inkDark     = color.NRGBA{0, 0, 0, 245}
	inkOnShade  = color.NRGBA{242, 242, 242, 241}
)

func (p *Plate) trim() (color.NRGBA, bool) {
	switch p.Style {
	case "silver":
		return plateSilver, true
	case "gold":
		return plateGold, true
	}
	return color.NRGBA{}, false
}

// glassFill returns the plate's colour at x across [0,1] and its label ink.
func (p *Plate) glassFill(art *artColors) (func(float64) rgbf, color.NRGBA) {
	if p.Glass != nil && p.Glass.Tone == "shade" {
		l, r := art.shades(art.foot, 1)
		c := l.mix(r, .5)
		return func(float64) rgbf { return c }, inkOnShade
	}
	tone, sat := "soft", 1.0
	if p.Glass != nil {
		tone, sat = p.Glass.Tone, p.Glass.saturation()
	}
	c := art.glassColor(tone, sat)
	return func(float64) rgbf { return c }, inkDark
}

// softened is part of a poster, blurred. A wide blur is kept on a shrunken
// copy, since nothing finer survives it, and read between its samples.
type softened struct {
	img    *image.RGBA // read as is when there is no blur
	origin image.Point
	step   int
	w, h   int
	c      [3][]float32
}

func (s *softened) at(x, y int) rgbf {
	if s.img != nil {
		p := s.img.Pix[s.img.PixOffset(x, y):]
		return rgbf{float64(p[0]) / 255, float64(p[1]) / 255, float64(p[2]) / 255}
	}
	f := float32(s.step)
	fx, fy := (float32(x-s.origin.X)+.5)/f-.5, (float32(y-s.origin.Y)+.5)/f-.5
	x0, y0 := int(fx+1)-1, int(fy+1)-1
	tx, ty := fx-float32(x0), fy-float32(y0)
	xa, xb := min(max(x0, 0), s.w-1), min(max(x0+1, 0), s.w-1)
	ya, yb := min(max(y0, 0), s.h-1)*s.w, min(max(y0+1, 0), s.h-1)*s.w
	var out rgbf
	for k := range out {
		p := s.c[k]
		top := p[ya+xa] + (p[ya+xb]-p[ya+xa])*tx
		bot := p[yb+xa] + (p[yb+xb]-p[yb+xa])*tx
		out[k] = float64(top + (bot-top)*ty)
	}
	return out
}

// soften blurs img under rect by sigma pixels.
func soften(img *image.RGBA, rect image.Rectangle, sigma float64) *softened {
	b := img.Bounds()
	rect = rect.Intersect(b)
	if sigma < .5 || rect.Empty() {
		return &softened{img: img}
	}
	pad := int(math.Ceil(sigma * 3))
	area := rect.Inset(-pad).Intersect(b)
	f := max(1, int(sigma/3))
	out := &softened{origin: area.Min, step: f, w: (area.Dx() + f - 1) / f, h: (area.Dy() + f - 1) / f}
	var small [3][]float64
	for k := range small {
		small[k] = make([]float64, out.w*out.h)
	}
	for sy := range out.h {
		for sx := range out.w {
			var sum [3]int
			n := 0
			x0 := area.Min.X + sx*f
			x1 := min(area.Max.X, x0+f)
			for y := area.Min.Y + sy*f; y < min(area.Max.Y, area.Min.Y+(sy+1)*f); y++ {
				i := img.PixOffset(x0, y)
				for range x1 - x0 {
					sum[0] += int(img.Pix[i])
					sum[1] += int(img.Pix[i+1])
					sum[2] += int(img.Pix[i+2])
					i += 4
					n++
				}
			}
			for k := range small {
				small[k][sy*out.w+sx] = float64(sum[k]) / float64(n) / 255
			}
		}
	}
	for k := range small {
		blurred := blurPlane(small[k], out.w, out.h, sigma/float64(f))
		out.c[k] = make([]float32, len(blurred))
		for i, v := range blurred {
			out.c[k][i] = float32(v)
		}
	}
	return out
}

// blurPlane is a Gaussian blur with repeating edges, unrounded.
func blurPlane(src []float64, w, h int, sigma float64) []float64 {
	half := int(math.Ceil(sigma * 3))
	kernel := make([]float64, 2*half+1)
	sum := 0.0
	for i := range kernel {
		d := float64(i - half)
		kernel[i] = math.Exp(-d * d / (2 * sigma * sigma))
		sum += kernel[i]
	}
	for i := range kernel {
		kernel[i] /= sum
	}
	tmp, out := make([]float64, len(src)), make([]float64, len(src))
	for y := range h {
		for x := range w {
			for i, k := range kernel {
				tmp[y*w+x] += k * src[y*w+min(max(x+i-half, 0), w-1)]
			}
		}
	}
	for y := range h {
		for x := range w {
			for i, k := range kernel {
				out[y*w+x] += k * tmp[min(max(y+i-half, 0), h-1)*w+x]
			}
		}
	}
	return out
}

// layPixel lays c at alpha a (0–1) over a pixel, keeping its own alpha so a
// layer can also be drawn onto an empty canvas.
func layPixel(dst *image.RGBA, i int, c rgbf, a float64) {
	if a <= 0 {
		return
	}
	for k := range 3 {
		dst.Pix[i+k] = uint8(math.Round(min(255, max(0, c[k]*255*a+float64(dst.Pix[i+k])*(1-a)))))
	}
	dst.Pix[i+3] = uint8(math.Round(min(255, 255*a+float64(dst.Pix[i+3])*(1-a))))
}

// boxCoverage is how much of pixel (x, y) lies inside the rounded box,
// from the distance to its outline.
func boxCoverage(x, y int, x0, y0, x1, y1, radius float64) float64 {
	px, py := float64(x)+.5, float64(y)+.5
	cx, cy := (x0+x1)/2, (y0+y1)/2
	dx := math.Abs(px-cx) - (x1-x0)/2 + radius
	dy := math.Abs(py-cy) - (y1-y0)/2 + radius
	d := min(max(dx, dy), 0) + math.Hypot(max(dx, 0), max(dy, 0)) - radius
	return min(1, max(0, .5-d))
}
