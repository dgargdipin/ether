package landscapelook

import (
	"image"
	"image/color"
	"image/draw"
	"strconv"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/onair/fonts"
	"github.com/braedonsaunders/ether/internal/overlays/posterink"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
)

var inter = sync.OnceValues(func() (*opentype.Font, error) { return fonts.Parse("inter") })

func face(size float64) (font.Face, error) {
	f, err := inter()
	if err != nil {
		return nil, err
	}
	return opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingNone})
}

func (l Layout) PaintLogo(dst *image.RGBA) {
	if l.logoRect.Empty() {
		return
	}
	r := l.logoRect
	sprite := image.NewRGBA(r)
	xdraw.CatmullRom.Scale(sprite, r, l.content.Logo, l.logoSource, draw.Src, nil)
	shadow(dst, sprite, r, image.Pt(0, nearest(3*l.scale)), 5*l.scale, .60)
	draw.Draw(dst, r, sprite, r.Min, draw.Over)
}

func badgeColor(c color.NRGBA, colored bool) (fill, ink color.NRGBA) {
	pale := rgb(238, 238, 240)
	if chroma(c) == 0 {
		l := luminance(c)
		if colored {
			return mix(rgb(21, 30, 42), rgb(57, 66, 77), l/255), pale
		}
		v := channel(222 - (l-128)*87/127)
		return rgb(v, v, v), rgb(0, 0, 0)
	}
	l := luminance(c)
	saturation := chroma(c)
	if float64(c.G) > float64(max(c.R, c.B))*1.11 {
		return rgb(channel(float64(c.R)*1.75+14), channel(float64(c.G)*1.75+14), channel(float64(c.B)*1.75+14)), pale
	}
	// The colored shade uses a lower lift for the low-chroma badge colors.
	// Saturated blue keeps the brighter treatment in both observed variants.
	boost := max(0, 1-saturation/115)
	lift := 38 + 32*boost
	if colored {
		lift -= 33 * boost
	}
	if l > 81 {
		lift += min(27, (l-81)*1.2)
	}
	r := float64(c.R)*1.25 + lift
	g := float64(c.G)*1.24 + lift - 7
	b := float64(c.B)*1.23 + lift - 5
	if colored {
		b += 17 * boost
	}
	return rgb(channel(r), channel(g), channel(b)), rgb(0, 0, 0)
}

func (l Layout) PaintBadge(dst *image.RGBA, p Palette) error {
	label := strings.ToUpper(strings.TrimSpace(l.content.Label))
	if label == "" {
		return nil
	}
	k := l.scale * pick(l.set.BadgeScale, 1)
	labelScale := k * pick(l.set.BadgeLabelScale, 1)
	f, err := face(27 * labelScale)
	if err != nil {
		return err
	}
	defer f.Close()
	height := max(1, nearest(53*k))
	ls := posterink.LineStyle{Face: f, Align: posterink.Center, Weight: 1.75 * labelScale, Tracking: .25 * labelScale, VerticalOffset: nearest(1.7 * k)}
	width := min(l.bounds.Dx()-nearest(105*l.scale), posterink.LabelWidth(ls, label)+nearest(52*k))
	x, y := l.badgeAnchor.X, l.badgeAnchor.Y
	if l.badgeRight {
		x -= width
	}
	r := image.Rect(x, y, x+width, y+height)
	if r.Empty() {
		return nil
	}
	fill, ink := badgeColor(p.badge, l.set.Shade == "colored")
	mask := image.NewRGBA(r)
	posterink.RoundRect(mask, r, float64(height)/2, rgb(255, 255, 255))
	shadow(dst, mask, r, image.Pt(0, nearest(8*k)), 14*k, .57)
	for y := max(r.Min.Y, dst.Rect.Min.Y); y < min(r.Max.Y, dst.Rect.Max.Y); y++ {
		t := (float64(y-r.Min.Y)/float64(max(1, r.Dy()-1)) - .5) * .16
		c := fill
		if chroma(p.badge) > 0 {
			c.R = channel(float64(c.R) + 1.5 + t*(float64(p.badgeBottom.R)-float64(p.badgeTop.R)))
			c.G = channel(float64(c.G) + t*(float64(p.badgeBottom.G)-float64(p.badgeTop.G)))
			c.B = channel(float64(c.B) + .6*t*(float64(p.badgeBottom.B)-float64(p.badgeTop.B)))
		}
		for x := max(r.Min.X, dst.Rect.Min.X); x < min(r.Max.X, dst.Rect.Max.X); x++ {
			if a := mask.RGBAAt(x, y).A; a > 0 {
				over(dst, x, y, c, float64(a)/255)
			}
		}
	}
	ls.Ink = ink
	labelBox := r.Inset(nearest(9 * k)).Add(image.Pt(nearest(k), 0))
	posterink.PaintInfoLabel(dst, labelBox, label, ls)
	return nil
}

func (l Layout) PaintDetails(dst *image.RGBA) error {
	score := ""
	if l.content.Score > 0 {
		score = strconv.Itoa(nearest(l.content.Score))
	}
	segments := posterink.InfoSegments(posterink.Fields{Genre: l.content.Genre, Year: l.content.Year, Score: score}, []posterink.FieldPart{
		{Field: posterink.Genre},
		{Field: posterink.Year, Before: []posterink.SegmentKind{posterink.Bullet}},
		{Field: posterink.Score, Before: []posterink.SegmentKind{posterink.Bullet}},
	}, false)
	if len(segments) == 0 {
		return nil
	}
	k := l.scale * pick(l.set.DetailsScale, 1)
	f, err := face(34.875 * k)
	if err != nil {
		return err
	}
	defer f.Close()
	b := l.bounds
	left, right := b.Min.X+nearest(57*l.scale), b.Max.X-nearest(45*l.scale)
	foot := b.Max.Y - nearest(43*l.scale)
	box := image.Rect(left, foot-nearest(25*k), right, foot)
	align := posterink.Right
	switch l.detailsAlign {
	case "left":
		align = posterink.Left
	case "center":
		align = posterink.Center
	}
	style := posterink.LineStyle{
		Face: f, Align: align, Gap: (15*pick(l.set.DetailsScale, 1) + 3.8) * l.scale, BulletSize: 10 * k, Weight: 1.8 * k, Tracking: .7 * k, VerticalOffset: nearest(k),
		Ink:     color.NRGBA{R: 240, G: 241, B: 242, A: 220},
		MarkInk: color.NRGBA{R: 188, G: 189, B: 190, A: 135},
	}
	sprite := image.NewRGBA(box)
	posterink.PaintInfoLine(sprite, box, segments, style)
	shadow(dst, sprite, box, image.Pt(0, nearest(2*k)), 3.5*k, .50)
	draw.Draw(dst, box, sprite, box.Min, draw.Over)
	return nil
}

// Three separable box passes approximate the observed soft shadows. Restrict
// the convolution to the layer rectangle plus its padded support.
func shadow(dst *image.RGBA, src image.Image, r image.Rectangle, offset image.Point, sigma, strength float64) {
	radius := max(1, nearest(sigma))
	padded := r.Inset(-radius * 3)
	w, h := padded.Dx(), padded.Dy()
	a, b := make([]float32, w*h), make([]float32, w*h)
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			_, _, _, alpha := src.At(x, y).RGBA()
			a[(y-padded.Min.Y)*w+x-padded.Min.X] = float32(alpha) / 65535
		}
	}
	for pass := 0; pass < 3; pass++ {
		blurAxes(b, a, h, w, w, 1, radius)
		blurAxes(a, b, w, h, 1, w, radius)
	}
	black := rgb(0, 0, 0)
	bounds := padded.Add(offset).Intersect(dst.Bounds())
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			opacity := strength * float64(a[(y-offset.Y-padded.Min.Y)*w+x-offset.X-padded.Min.X])
			if opacity >= .5/255 {
				over(dst, x, y, black, opacity)
			}
		}
	}
}

func blurAxes(dst, src []float32, lines, length, lineStep, step, radius int) {
	divisor := float32(2*radius + 1)
	for line := 0; line < lines; line++ {
		base := line * lineStep
		var sum float32
		for i := 0; i < min(radius, length); i++ {
			sum += src[base+i*step]
		}
		for i := 0; i < length; i++ {
			if add := i + radius; add < length {
				sum += src[base+add*step]
			}
			dst[base+i*step] = sum / divisor
			if drop := i - radius; drop >= 0 {
				sum -= src[base+drop*step]
			}
		}
	}
}
