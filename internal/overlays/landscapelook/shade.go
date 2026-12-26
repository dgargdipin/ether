package landscapelook

import (
	"image"
	"image/color"
	"math"
)

type colorMean struct{ r, g, b, weight float64 }

func (m *colorMean) add(c color.NRGBA, w float64) {
	m.r += float64(c.R) * w
	m.g += float64(c.G) * w
	m.b += float64(c.B) * w
	m.weight += w
}

func (m colorMean) color() color.NRGBA {
	return rgb(channel(m.r/m.weight), channel(m.g/m.weight), channel(m.b/m.weight))
}

func sample(art image.Image, u, v float64) color.NRGBA {
	b := art.Bounds()
	x := b.Min.X + min(b.Dx()-1, int(unit(u)*float64(b.Dx())))
	y := b.Min.Y + min(b.Dy()-1, int(unit(v)*float64(b.Dy())))
	return color.NRGBAModel.Convert(art.At(x, y)).(color.NRGBA)
}

type Palette struct {
	shadeLeft, shadeRight        color.NRGBA
	badge, badgeTop, badgeBottom color.NRGBA
}

func (l Layout) Sample(art image.Image) Palette {
	b := art.Bounds()
	if b.Empty() {
		return Palette{}
	}
	var left, right, badge, badgeTop, badgeBottom colorMean
	for j := 0; j < 16; j++ {
		// Sample the upper art for the wide shade. Reject bright highlights
		// smoothly so a single light patch does not dictate the bottom hue.
		v := (float64(j) + .5) / 16 * .48
		for i := 0; i < 32; i++ {
			u := (float64(i) + .5) / 32
			c := sample(art, u, v)
			weight := math.Exp(-math.Pow((luminance(c)-63)/25, 2) - math.Pow((v-(.095+.20*u))/.13, 2))
			left.add(c, weight*math.Exp(-math.Pow(u/.39, 2)))
			right.add(c, weight*math.Exp(-math.Pow((1-u)/.39, 2)))
		}
	}
	bx := float64(l.badgeAnchor.X - b.Min.X)
	if l.badgeRight {
		bx -= 70 * l.scale
	} else {
		bx += 53 * l.scale
	}
	by := float64(l.badgeAnchor.Y-b.Min.Y) + 19*l.scale
	for j := -3; j <= 3; j++ {
		for i := -3; i <= 3; i++ {
			u := (bx + float64(i)*12*l.scale) / float64(b.Dx())
			v := (by + float64(j)*7*l.scale) / float64(b.Dy())
			badge.add(sample(art, u, v), 1)
			step := 17 * l.scale * pick(l.set.BadgeScale, 1) / float64(b.Dy())
			badgeTop.add(sample(art, u, v-step), 1)
			badgeBottom.add(sample(art, u, v+step), 1)
		}
	}
	return Palette{shadeLeft: left.color(), shadeRight: right.color(), badge: badge.color(), badgeTop: badgeTop.color(), badgeBottom: badgeBottom.color()}
}

type stop struct{ at, value float64 }

// The alpha profiles come from the measured flat fields, normalized to the
// observed reach. Linear interpolation between sample rows is an estimate.
var blackProfile = []stop{
	{0, 0}, {8, .008}, {18, .016}, {28, .031}, {48, .079}, {68, .146}, {88, .232}, {108, .334},
	{128, .444}, {148, .556}, {168, .657}, {188, .744}, {208, .805}, {218, .824}, {230, .83},
}
var colorProfile = []stop{
	{0, 0}, {8, .016}, {18, .031}, {28, .063}, {48, .157}, {68, .278}, {88, .425}, {108, .575},
	{128, .711}, {148, .827}, {168, .906}, {188, .950}, {208, .974}, {230, .98},
}

func fade(stops []stop, t float64) float64 {
	pos := unit(t) * 230
	for i := 1; i < len(stops); i++ {
		a, b := stops[i-1], stops[i]
		if pos <= b.at {
			return a.value + (b.value-a.value)*(pos-a.at)/(b.at-a.at)
		}
	}
	return stops[len(stops)-1].value
}

func shadeTone(c color.NRGBA, t, vividness float64, flat bool) color.NRGBA {
	// Darken the middle of the band, then recover toward the canvas foot.
	step := unit((t - .16) / .84)
	lift := step * step * (3 - 2*step)
	if chroma(c) == 0 {
		return mix(rgb(31, 43, 57), rgb(51, 72, 100), lift)
	}
	if flat {
		return mix(rgb(channel(float64(c.R)*.56), channel(float64(c.G)*.58), channel(float64(c.B)*.51)),
			rgb(c.R, channel(float64(c.G)*.89), channel(float64(c.B)*.79)), lift)
	}
	r, g, b := float64(c.R), float64(c.G), float64(c.B)
	cool := unit((b - r - 11) / 32)
	chromaGain := vividness - 1
	tone := rgb(channel(r*.735+chromaGain*(24-31*cool)),
		channel(g*(.775+.178*cool)-chromaGain*13),
		channel(b*(.758+.098*cool)+chromaGain*(27+28*cool)))
	return mix(rgb(channel(float64(tone.R)*.61), channel(float64(tone.G)*.68), channel(float64(tone.B)*.64)),
		tone, lift)
}

func (l Layout) PaintShade(dst *image.RGBA, p Palette) {
	if l.set.Shade == "" || l.set.Shade == "off" {
		return
	}
	b := dst.Bounds()
	reach := pick(l.set.ShadeReach, 230.0/563) * float64(b.Dy())
	length := max(1, reach)
	first := max(b.Min.Y, b.Max.Y-int(math.Ceil(length)))
	flat := p.shadeLeft == p.shadeRight
	for y := first; y < b.Max.Y; y++ {
		t := unit(1 - float64(b.Max.Y-1-y)/length)
		if l.set.Shade == "black" {
			a := fade(blackProfile, t)
			for x := b.Min.X; x < b.Max.X; x++ {
				over(dst, x, y, rgb(0, 0, 0), a)
			}
			continue
		}
		a := fade(colorProfile, t)
		for x := b.Min.X; x < b.Max.X; x++ {
			u := float64(x-b.Min.X) / float64(max(1, b.Dx()-1))
			c := mix(p.shadeLeft, p.shadeRight, u)
			over(dst, x, y, shadeTone(c, t, pick(l.set.TintChroma, 1), flat), a)
		}
	}
}
