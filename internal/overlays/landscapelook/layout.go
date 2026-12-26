// Package landscapelook paints the optional Poster Studio landscape treatment.
// Coordinates are in the output canvas space. Each operation paints one layer.
package landscapelook

import (
	"errors"
	"image"
	"image/color"
	"math"
)

type Settings struct {
	Shade           string  `json:"shade,omitempty"`
	ShadeReach      float64 `json:"shadeReach,omitempty"`
	TintChroma      float64 `json:"tintChroma,omitempty"`
	BadgeAnchor     string  `json:"badgeAnchor,omitempty"`
	BadgeLabelScale float64 `json:"badgeLabelScale,omitempty"`
	BadgeScale      float64 `json:"badgeScale,omitempty"`
	LogoAnchor      string  `json:"logoAnchor,omitempty"`
	LogoWidth       float64 `json:"logoWidth,omitempty"`
	LogoHeight      float64 `json:"logoHeight,omitempty"`
	DetailsAlign    string  `json:"detailsAlign,omitempty"`
	DetailsScale    float64 `json:"detailsScale,omitempty"`
}

func (s Settings) Validate() error {
	valid := func(value string, choices ...string) bool {
		if value == "" {
			return true
		}
		for _, choice := range choices {
			if choice == value {
				return true
			}
		}
		return false
	}
	if !valid(s.Shade, "off", "black", "colored") ||
		!valid(s.BadgeAnchor, "top-left", "top-right", "bottom-left", "bottom-right") ||
		!valid(s.LogoAnchor, "left", "center", "right", "top-left") ||
		!valid(s.DetailsAlign, "left", "center", "right") ||
		!between(s.ShadeReach, 1) || !between(s.TintChroma, 2) ||
		!between(s.LogoWidth, 1) || !between(s.LogoHeight, 1) ||
		!between(s.BadgeLabelScale, 2) || !between(s.BadgeScale, 3) || !between(s.DetailsScale, 2) {
		return errors.New("invalid landscape composition settings")
	}
	return nil
}

type Content struct {
	Label string
	Genre string
	Year  int
	Score float64 // out of 100
	Logo  image.Image
}

type Layout struct {
	bounds       image.Rectangle
	set          Settings
	content      Content
	scale        float64
	logoSource   image.Rectangle
	logoRect     image.Rectangle
	badgeAnchor  image.Point
	badgeRight   bool
	detailsAlign string
}

func Plan(bounds image.Rectangle, c Content, s Settings) Layout {
	w, h := float64(bounds.Dx()), float64(bounds.Dy())
	k := h / 563
	l := Layout{bounds: bounds, set: s, content: c, scale: k}
	left, right := 55*k, w-46*k
	foot := h - 43*k
	if c.Logo != nil {
		l.logoSource = visibleBounds(c.Logo)
		if !l.logoSource.Empty() {
			maxWidth, maxHeight := 420*k, 161*k
			if s.LogoAnchor == "top-left" {
				maxWidth, maxHeight = 350*k, 134*k
			}
			maxWidth = min(w-left-46*k, pick(s.LogoWidth, maxWidth/w)*w)
			maxHeight = pick(s.LogoHeight, maxHeight/h) * h
			sourceWidth := float64(l.logoSource.Dx()) * 1.0035
			r := min(maxWidth/sourceWidth, maxHeight/float64(l.logoSource.Dy()))
			tw, th := nearest(sourceWidth*r), nearest(float64(l.logoSource.Dy())*r)
			x, y := left, foot-float64(th)
			switch s.LogoAnchor {
			case "center":
				x = (w - float64(tw)) / 2
				y -= 50 * k
			case "right":
				x = right - float64(tw)
			case "top-left":
				y = 43 * k
			}
			p := image.Pt(nearest(x), nearest(y)).Add(bounds.Min)
			l.logoRect = image.Rectangle{Min: p, Max: p.Add(image.Pt(tw, th))}
		}
	}
	l.detailsAlign = s.DetailsAlign
	if l.detailsAlign == "" {
		switch s.LogoAnchor {
		case "center":
			l.detailsAlign = "center"
		case "right", "top-left":
			l.detailsAlign = "left"
		default:
			l.detailsAlign = "right"
		}
	}
	x, y := left, 42*k
	switch s.BadgeAnchor {
	case "top-right":
		x = right + 1*k
		l.badgeRight = true
	case "bottom-left":
		y = 281 * k
	case "bottom-right":
		x = right + 1*k
		y = h - 152*k
		l.badgeRight = true
	}
	if (s.BadgeAnchor == "" || s.BadgeAnchor == "top-left") && s.LogoAnchor == "top-left" && !l.logoRect.Empty() {
		y = float64(l.logoRect.Max.Y-bounds.Min.Y) + 25*k
	}
	l.badgeAnchor = image.Pt(nearest(x), nearest(y)).Add(bounds.Min)
	return l
}

func visibleBounds(src image.Image) image.Rectangle {
	b := src.Bounds()
	visible := image.Rectangle{Min: b.Max, Max: b.Min}
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := src.At(x, y).RGBA()
			if a == 0 {
				continue
			}
			visible.Min.X = min(x, visible.Min.X)
			visible.Min.Y = min(y, visible.Min.Y)
			visible.Max.X = max(x+1, visible.Max.X)
			visible.Max.Y = max(y+1, visible.Max.Y)
		}
	}
	return visible
}

func between(v, upper float64) bool { return v >= 0 && v <= upper }
func pick(v, fallback float64) float64 {
	if v > 0 {
		return v
	}
	return fallback
}
func unit(v float64) float64        { return min(1, max(0, v)) }
func nearest(v float64) int         { return int(math.Round(v)) }
func channel(v float64) uint8       { return uint8(nearest(min(255, max(0, v)))) }
func rgb(r, g, b uint8) color.NRGBA { return color.NRGBA{R: r, G: g, B: b, A: 255} }
func mix(a, b color.NRGBA, t float64) color.NRGBA {
	lerp := func(x, y uint8) uint8 { return channel(float64(x) + (float64(y)-float64(x))*t) }
	return rgb(lerp(a.R, b.R), lerp(a.G, b.G), lerp(a.B, b.B))
}
func luminance(c color.NRGBA) float64 {
	return .2126*float64(c.R) + .7152*float64(c.G) + .0722*float64(c.B)
}
func chroma(c color.NRGBA) float64 { return float64(max(c.R, c.G, c.B) - min(c.R, c.G, c.B)) }
func over(dst *image.RGBA, x, y int, c color.NRGBA, opacity float64) {
	a := int(channel(opacity * 255))
	i := dst.PixOffset(x, y)
	for n, v := range [4]uint8{c.R, c.G, c.B, 255} {
		dst.Pix[i+n] = uint8((int(v)*a + int(dst.Pix[i+n])*(255-a) + 127) / 255)
	}
}
