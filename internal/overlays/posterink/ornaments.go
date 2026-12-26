package posterink

import (
	"image"
	"image/color"
	"image/draw"
	"math"
)

// ScoreBarStyle separates geometry from score-to-palette policy. This lets
// an editor provide a palette or a flat tint without modifying layout.
type ScoreBarStyle struct {
	Edge                               bool
	Radius                             float64
	Track, TrackLip                    color.NRGBA
	Start, End                         color.NRGBA
	Gloss, Glow                        color.NRGBA
	LipHeight, GlossOffset, GlowRadius float64
}

func blendColors(a, b color.NRGBA, t float64) color.NRGBA {
	t = unit(t)
	mix := func(x, y uint8) uint8 { return uint8(nearest(float64(x) + (float64(y)-float64(x))*t)) }
	return color.NRGBA{R: mix(a.R, b.R), G: mix(a.G, b.G), B: mix(a.B, b.B), A: mix(a.A, b.A)}
}

// PaintScoreBar paints a clipped fill over a complete track. A floating
// fill inherits the left cap of its track and has a straight advancing edge.
// An edge bar starts square and reserves the rounded cap for its end.
func PaintScoreBar(dst draw.Image, track image.Rectangle, fraction float64, style ScoreBarStyle) {
	if track.Empty() || math.IsNaN(fraction) {
		return
	}
	fraction = unit(fraction)
	extent := float64(nearest(float64(track.Dx()) * fraction))
	left, top, right, bottom := float64(track.Min.X), float64(track.Min.Y), float64(track.Max.X), float64(track.Max.Y)
	radius := min(max(0, style.Radius), float64(track.Dy())/2, float64(track.Dx())/2)
	trackDistance := func(x, y float64) float64 {
		if style.Edge {
			return roundDistance(x, y, left, top, right, bottom, 0)
		}
		return roundDistance(x, y, left, top, right, bottom, radius)
	}
	filledDistance := func(x, y float64) float64 {
		end := left + extent
		if style.Edge {
			capRadius := min(radius, extent/2)
			// Extend the rounded rectangle to the left, then cut its left
			// cap from the mask at the actual beginning of the track.
			return max(left-x, roundDistance(x, y, left-capRadius, top, end, bottom, capRadius))
		}
		return max(x-end, trackDistance(x, y))
	}
	if extent > 0 && style.GlowRadius > 0 && style.Glow.A > 0 {
		pad := nearest(style.GlowRadius) + 1
		glowBounds := image.Rect(track.Min.X, track.Min.Y, track.Min.X+nearest(extent), track.Max.Y).Inset(-pad).Intersect(dst.Bounds())
		for y := glowBounds.Min.Y; y < glowBounds.Max.Y; y++ {
			for x := glowBounds.Min.X; x < glowBounds.Max.X; x++ {
				d := max(0, filledDistance(float64(x)+.5, float64(y)+.5))
				a := unit(1 - d/style.GlowRadius)
				blend(dst, x, y, style.Glow, a*a)
			}
		}
	}
	bounds := track.Intersect(dst.Bounds())
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			px, py := float64(x)+.5, float64(y)+.5
			ink := style.Track
			if style.Edge && py-top < style.LipHeight {
				ink = style.TrackLip
			}
			blend(dst, x, y, ink, .5-trackDistance(px, py))
			if extent == 0 {
				continue
			}
			a := .5 - filledDistance(px, py)
			ink = blendColors(style.Start, style.End, (px-left)/extent)
			blend(dst, x, y, ink, a)
			if style.Gloss.A > 0 && math.Abs(py-top-style.GlossOffset) < .5 {
				blend(dst, x, y, style.Gloss, a)
			}
		}
	}
}

type SashStyle struct {
	Right bool
	// Reach is the intersection of the center line with either corner edge,
	// measured along that edge. Thickness is perpendicular to the band.
	Reach, Thickness           float64
	OuterWidth, InsetWidth     float64
	Outer, Inset, Body, Shadow color.NRGBA
	ShadowReach                float64
	Label                      LineStyle
}

type SashLayout struct {
	canvas                  image.Rectangle
	style                   SashStyle
	centerX, centerY        float64
	cos, sin                float64
	labelWidth, labelHeight int
}

// CornerBandAnchor resolves a measured inset against the diagonal span
// of a band. The raster grid can be finer than the destination pixels.
func CornerBandAnchor(width, length, thickness, grid, insetX, insetY float64, right bool) (float64, float64) {
	span := math.Ceil(math.Hypot(length, length)/2*grid+math.Hypot(thickness, thickness)/2*grid) / grid
	pixels := math.Floor(span)
	x := math.Floor(pixels*insetX) - span/2
	if right {
		x = width - x
	}
	return x, span/2 - math.Floor(pixels*insetY)
}

// LayoutSash positions a 45-degree band and centers its label on the
// segment between the two canvas edges.
func LayoutSash(canvas image.Rectangle, style SashStyle) SashLayout {
	l := SashLayout{canvas: canvas, style: style, cos: math.Sqrt(.5), sin: -math.Sqrt(.5)}
	l.centerX = float64(canvas.Min.X) + style.Reach/2
	if style.Right {
		l.centerX = float64(canvas.Max.X) - style.Reach/2
		l.sin = -l.sin
	}
	l.centerY = float64(canvas.Min.Y) + style.Reach/2
	l.labelWidth = max(1, nearest(style.Reach*math.Sqrt2*.94))
	l.labelHeight = max(1, nearest(style.Thickness-2*(style.OuterWidth+style.InsetWidth)))
	return l
}

func (l SashLayout) Paint(dst draw.Image, label string) {
	s := l.style
	if s.Thickness <= 0 || s.Reach <= 0 || l.canvas.Empty() {
		return
	}
	half := s.Thickness / 2
	b := l.canvas
	run := nearest(s.Reach+math.Sqrt2*(half+max(0, s.ShadowReach))) + 1
	b.Max.Y = min(b.Max.Y, b.Min.Y+run)
	if s.Right {
		b.Min.X = max(b.Min.X, b.Max.X-run)
	} else {
		b.Max.X = min(b.Max.X, b.Min.X+run)
	}
	b = b.Intersect(dst.Bounds())
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			dx, dy := float64(x)+.5-l.centerX, float64(y)+.5-l.centerY
			d := math.Abs(-dx*l.sin + dy*l.cos)
			if s.ShadowReach > 0 && d > half-.5 {
				outside := max(0, d-half)
				u := unit(1 - outside/s.ShadowReach)
				blend(dst, x, y, s.Shadow, u*u*u)
			}
			a := .5 + half - d
			if a <= 0 {
				continue
			}
			ink := s.Body
			inner := half - s.OuterWidth
			inset := inner - s.InsetWidth
			if s.InsetWidth > 0 {
				ink = blendColors(ink, s.Inset, .5+d-inset)
			}
			if s.OuterWidth > 0 {
				ink = blendColors(ink, s.Outer, .5+d-inner)
			}
			blend(dst, x, y, ink, a)
		}
	}
	if s.Label.Face == nil || label == "" {
		return
	}
	mask := image.NewRGBA(image.Rect(0, 0, l.labelWidth, l.labelHeight))
	ls := s.Label
	ls.Align = Center
	PaintInfoLabel(mask, mask.Bounds(), label, ls)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			dx, dy := float64(x)+.5-l.centerX, float64(y)+.5-l.centerY
			sx := dx*l.cos + dy*l.sin + float64(l.labelWidth)/2 - .5
			sy := -dx*l.sin + dy*l.cos + float64(l.labelHeight)/2 - .5
			if sx < -1 || sy < -1 || sx >= float64(l.labelWidth) || sy >= float64(l.labelHeight) {
				continue
			}
			x0, y0 := int(math.Floor(sx)), int(math.Floor(sy))
			fx, fy := sx-float64(x0), sy-float64(y0)
			opacity := func(px, py int) float64 { return float64(mask.RGBAAt(px, py).A) / 255 }
			t := opacity(x0, y0)*(1-fx) + opacity(x0+1, y0)*fx
			u := opacity(x0, y0+1)*(1-fx) + opacity(x0+1, y0+1)*fx
			ink := ls.Ink
			ink.A = 255
			blend(dst, x, y, ink, t*(1-fy)+u*fy)
		}
	}
}
