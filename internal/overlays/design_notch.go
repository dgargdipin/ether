package overlays

import (
	"errors"
	"image"
	"image/color"
	"math"
	"strings"
)

// NotchLayer draws the ribbon as a tab hanging from the poster's edge, or
// as a chip standing free in a top corner.
//
// Its unscaled height is 56/500 of the width; the label sets its width
// from there.
type NotchLayer struct {
	// Position "center" hangs from the top edge, "edgeLeft" and
	// "edgeRight" from a side with the label turned, "left" and "right"
	// are chips.
	Position string `json:"position"`
	// OffsetX moves a chip in from its side, as a fraction of the width.
	// OffsetY moves a tab or chip down, as a fraction of the height; for a
	// side tab it is the tab's centre.
	OffsetX float64 `json:"offsetX"`
	OffsetY float64 `json:"offsetY"`
	// Width is the least width and Height the height, each as a scale.
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	// Font is the label size as a fraction of the notch's height.
	Font float64 `json:"font"`
	// Pad scales the height alone, leaving the label's size.
	Pad float64 `json:"pad"`
	// Opacity is a black, silver or gold body's.
	Opacity float64 `json:"opacity"`
	Plate
	// TextColor is the label's; empty suits the plate.
	TextColor string `json:"textColor,omitempty"`
}

func normalizeNotchLayer(v *NotchLayer) {
	if v.Position = strings.TrimSpace(v.Position); v.Position == "" {
		v.Position = "center"
	}
	for _, d := range []struct {
		p *float64
		v float64
	}{{&v.Width, 1}, {&v.Height, 1}, {&v.Font, .43}, {&v.Pad, 1}, {&v.Opacity, .92}} {
		if *d.p == 0 {
			*d.p = d.v
		}
	}
	normalizePlate(&v.Plate, .75)
	v.TextColor = strings.ToLower(v.TextColor)
}

func validateNotchLayer(v *NotchLayer) error {
	switch v.Position {
	case "center", "left", "right", "edgeLeft", "edgeRight":
	default:
		return errors.New("notch position is not valid")
	}
	if !inRange(v.OffsetX, -.05, .25) || !inRange(v.OffsetY, -.02, .95) || !inRange(v.Width, .5, 2) ||
		!inRange(v.Height, .5, 2) || !inRange(v.Font, .1, 1) || !inRange(v.Pad, .5, 1.5) || !inRange(v.Opacity, 0, 1) ||
		(v.TextColor != "" && !validHex(v.TextColor)) {
		return errors.New("notch is out of range")
	}
	return validatePlate(&v.Plate)
}

func cloneNotchLayer(v *NotchLayer) *NotchLayer {
	if v == nil {
		return nil
	}
	out := *v
	out.Glass = cloneGlass(v.Glass)
	return &out
}

func (v *NotchLayer) chip() bool { return v.Position == "left" || v.Position == "right" }

// paintNotch draws the notch with label. under is the poster below it,
// which its glass shows softened.
func (s *Service) paintNotch(dst, under *image.RGBA, l *DesignLayers, art *artColors, label string) error {
	v := l.Notch
	b := dst.Bounds()
	W, H := float64(b.Dx()), float64(b.Dy())
	k := W / 500
	unit := 56 * k * v.Height
	size := math.Floor(unit * v.Font)
	padX := unit * .36
	h := math.Round(unit * v.Pad)
	least := 140 * k * v.Width
	if v.chip() {
		h = math.Round(unit * v.Pad * .815)
		padX, least = unit*.32, 0
	}
	most := .7 * W
	lt, err := s.labelText(l, size)
	if err != nil {
		return err
	}
	for lt.width(label) > most && size > 6 {
		size--
		if lt, err = s.labelText(l, size); err != nil {
			return err
		}
	}
	tw := lt.width(label)
	w := math.Round(min(most, max(least, tw+2*padX)))

	// The notch is laid out level, then turned for a side tab: level
	// (u, v) with v running from the edge inward.
	var x0, y0 float64
	switch v.Position {
	case "left":
		x0, y0 = math.Floor(W*(.045+v.OffsetX)), math.Floor(H*(.03+v.OffsetY))
	case "right":
		x0, y0 = W-math.Floor(W*(.045+v.OffsetX))-w, math.Floor(H*(.03+v.OffsetY))
	case "center":
		x0, y0 = math.Floor((W-w)/2), math.Round(H*v.OffsetY)
	}
	rect := image.Rect(int(x0), int(y0), int(x0+w), int(y0+h))
	side := v.Position == "edgeLeft" || v.Position == "edgeRight"
	if side {
		top := math.Floor(H*v.OffsetY - w/2)
		rect = image.Rect(0, int(top), int(h), int(top+w))
		if v.Position == "edgeRight" {
			rect = image.Rect(int(W-h), int(top), int(W), int(top+w))
		}
	}
	rect = rect.Add(b.Min)
	radius := h * .3
	// cover is the notch's shape shrunk by inset, in poster pixels.
	cover := func(x, y int, inset float64) float64 {
		X0, Y0, X1, Y1 := float64(rect.Min.X), float64(rect.Min.Y), float64(rect.Max.X), float64(rect.Max.Y)
		// The attached edge runs off the notch so its corners are square.
		run := radius + inset + 1
		switch v.Position {
		case "center":
			Y0 -= run
			if y < rect.Min.Y {
				return 0
			}
		case "edgeLeft":
			X0 -= run
			if x < rect.Min.X {
				return 0
			}
		case "edgeRight":
			X1 += run
			if x >= rect.Max.X {
				return 0
			}
		}
		return boxCoverage(x, y, X0+inset, Y0+inset, X1-inset, Y1-inset, max(0, radius-inset))
	}

	fill, ink := v.glassFill(art)
	var soft *softened
	if v.Style == "frosted" {
		soft = soften(under, rect, 20*k)
	}
	if v.chip() {
		paintSoftShadow(dst, rect, cover, 9*k, int(math.Round(2*k)), .37)
	}
	trim, trimmed := v.trim()
	trimW := 3 * k
	if v.Style != "frosted" {
		// A chip's label is a shade quieter than a tab's.
		switch {
		case trimmed && v.chip():
			ink = color.NRGBA{234, 234, 235, 255}
		case trimmed:
			ink = color.NRGBA{249, 249, 250, 255}
		case v.chip():
			ink = color.NRGBA{201, 201, 209, 255}
		default:
			ink = color.NRGBA{213, 213, 222, 255}
		}
	}
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		if y < b.Min.Y || y >= b.Max.Y {
			continue
		}
		for x := rect.Min.X; x < rect.Max.X; x++ {
			if x < b.Min.X || x >= b.Max.X {
				continue
			}
			a := cover(x, y, 0)
			if a <= 0 {
				continue
			}
			i := dst.PixOffset(x, y)
			switch {
			case soft != nil:
				t := (float64(x-rect.Min.X) + .5) / float64(rect.Dx())
				layPixel(dst, i, soft.at(x, y).mix(fill(t), v.Glass.Opacity), a)
			case !trimmed:
				body := v.Opacity
				if v.Position == "center" {
					body = 1
				}
				layPixel(dst, i, rgbf{10. / 255, 10. / 255, 12. / 255}, a*body)
			default:
				d := (float64(y-rect.Min.Y) + .5) / h
				if side {
					d = (float64(x-rect.Min.X) + .5) / h
				}
				layPixel(dst, i, toRGBF(plateSheen(d)), a*v.Opacity)
				edge := a - cover(x, y, trimW)
				layPixel(dst, i, toRGBF(trim).mix(rgbf{}, .1), edge*.94)
			}
		}
	}
	if v.TextColor != "" {
		ink = parseHexAccent(v.TextColor)
	}
	asc, desc := float64(lt.ascent), lt.descent()
	left, right := lt.inkSpan(label)
	tx := (w-(right-left))/2 - left
	ty := h/2 - (asc+desc)/2 - desc + math.Floor(asc*.22)
	if v.Style != "frosted" {
		// Light text on a dark plate sits a hair lower.
		if ty += .5; v.chip() {
			ty += .5
		}
	}
	if v.Style != "frosted" && !v.chip() {
		// A dark tab's label has a crisp black edge below and beside it.
		edge := color.NRGBA{A: 180}
		if side {
			paintTurnedLabel(dst, rect, lt, label, tx-k, ty+asc+k, edge)
		} else {
			lt.draw(dst, float64(rect.Min.X)+tx+k, float64(rect.Min.Y)+ty+k, label, edge)
		}
	}
	if !side {
		lt.draw(dst, float64(rect.Min.X)+tx, float64(rect.Min.Y)+ty, label, ink)
		return nil
	}
	paintTurnedLabel(dst, rect, lt, label, tx, ty+asc, ink)
	return nil
}

// plateSheen is a trimmed plate's near-black body: a little lighter and
// cooler through its middle.
func plateSheen(t float64) color.NRGBA {
	d := math.Abs(t-.5) * 2
	g := 5 + 9*math.Pow(1-min(1, d), 2)
	return color.NRGBA{uint8(math.Round(g)), uint8(math.Round(g)), uint8(math.Round(g + 2 + 4*(1-min(1, d)))), 255}
}

// paintSoftShadow lays a blurred black copy of a shape under it, dropped by
// drop pixels.
func paintSoftShadow(dst *image.RGBA, rect image.Rectangle, cover func(x, y int, inset float64) float64, sigma float64, drop int, strength float64) {
	area := rect.Inset(-int(math.Ceil(sigma * 3)))
	w, h := area.Dx(), area.Dy()
	mask := make([]float64, w*h)
	for y := range h {
		for x := range w {
			mask[y*w+x] = cover(area.Min.X+x, area.Min.Y+y, 0)
		}
	}
	mask = blurPlane(mask, w, h, sigma)
	for y := range h {
		for x := range w {
			p := image.Pt(area.Min.X+x, area.Min.Y+y+drop)
			if p.In(dst.Bounds()) {
				layPixel(dst, dst.PixOffset(p.X, p.Y), rgbf{}, mask[y*w+x]*strength)
			}
		}
	}
}
