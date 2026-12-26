package overlays

import (
	"errors"
	"image"
	"image/color"
	"math"
	"strings"
)

// TintLayer picks the poster's own colour. Everything a design tints or
// frosts from the art (shade bands, glass, the sash) shares this pick.
type TintLayer struct {
	// Source "auto" reads the art; "#rrggbb" fixes the colour.
	Source string `json:"source"`
	// Region "bands" reads the art under each shade band; "whole" reads
	// the whole poster.
	Region string `json:"region"`
	// Style "shade" keeps the colour dark enough for light text, "muted"
	// also greys it, "exact" leaves it as picked.
	Style string `json:"style"`
	// Flat uses one colour. Otherwise a poster with two strong colours
	// runs from one to the other across its width.
	Flat bool `json:"flat,omitempty"`
	// Saturation and Lightness scale the "shade" style; 1 is as picked.
	Saturation float64 `json:"saturation"`
	Lightness  float64 `json:"lightness"`
}

func defaultTintLayer() TintLayer {
	return TintLayer{Source: "auto", Region: "bands", Style: "shade", Saturation: 1, Lightness: 1}
}

func normalizeTintLayer(v *TintLayer) {
	d := defaultTintLayer()
	low := func(p *string, fallback string) {
		if *p = strings.ToLower(strings.TrimSpace(*p)); *p == "" {
			*p = fallback
		}
	}
	low(&v.Source, d.Source)
	low(&v.Region, d.Region)
	low(&v.Style, d.Style)
	if v.Saturation == 0 {
		v.Saturation = 1
	}
	if v.Lightness == 0 {
		v.Lightness = 1
	}
}

func validateTintLayer(v *TintLayer) error {
	if (v.Source != "auto" && !validHex(v.Source)) || (v.Region != "bands" && v.Region != "whole") ||
		(v.Style != "shade" && v.Style != "muted" && v.Style != "exact") ||
		!inRange(v.Saturation, .05, 2) || !inRange(v.Lightness, .3, 2) {
		return errors.New("poster tint is out of range")
	}
	return nil
}

// Glass is a frosted plate over softened art.
type Glass struct {
	// Tone "soft" is a pale cast of the poster colour, "vivid" its full
	// strength, "shade" the shade bands' colour with light text.
	Tone string `json:"tone"`
	// Opacity is how much of the plate hides the art.
	Opacity float64 `json:"opacity"`
	// Saturation scales the plate's colour; 1 is the tone's own.
	Saturation *float64 `json:"saturation,omitempty"`
}

func normalizeGlass(g *Glass, opacity float64) *Glass {
	if g == nil {
		return &Glass{Tone: "soft", Opacity: opacity}
	}
	if g.Tone = strings.ToLower(strings.TrimSpace(g.Tone)); g.Tone == "" {
		g.Tone = "soft"
	}
	return g
}

func validateGlass(g *Glass) error {
	if g == nil {
		return nil
	}
	if (g.Tone != "soft" && g.Tone != "vivid" && g.Tone != "shade") || !inRange(g.Opacity, 0, 1) ||
		(g.Saturation != nil && !inRange(*g.Saturation, 0, 2)) {
		return errors.New("glass is out of range")
	}
	return nil
}

func (g *Glass) saturation() float64 {
	if g == nil || g.Saturation == nil {
		return 1
	}
	return *g.Saturation
}

func cloneGlass(g *Glass) *Glass {
	if g == nil {
		return nil
	}
	v := *g
	if g.Saturation != nil {
		s := *g.Saturation
		v.Saturation = &s
	}
	return &v
}

// rgbf is a colour with channels in 0–1, sRGB encoded.
type rgbf [3]float64

func toRGBF(c color.NRGBA) rgbf {
	return rgbf{float64(c.R) / 255, float64(c.G) / 255, float64(c.B) / 255}
}

func (c rgbf) nrgba() color.NRGBA {
	u := func(v float64) uint8 { return uint8(math.Round(min(1, max(0, v)) * 255)) }
	return color.NRGBA{u(c[0]), u(c[1]), u(c[2]), 255}
}

func (c rgbf) mix(d rgbf, t float64) rgbf {
	for i := range c {
		c[i] += (d[i] - c[i]) * t
	}
	return c
}

func (c rgbf) maxMin() (float64, float64) {
	return max(c[0], c[1], c[2]), min(c[0], c[1], c[2])
}

// luma is perceived brightness, straight from the encoded channels.
func (c rgbf) luma() float64 { return .299*c[0] + .587*c[1] + .114*c[2] }

// luminance is WCAG relative luminance.
func (c rgbf) luminance() float64 {
	return .2126*srgbToLinear(c[0]) + .7152*srgbToLinear(c[1]) + .0722*srgbToLinear(c[2])
}

func srgbToLinear(v float64) float64 {
	if v <= .04045 {
		return v / 12.92
	}
	return math.Pow((v+.055)/1.055, 2.4)
}

func linearToSRGB(v float64) float64 {
	if v <= .0031308 {
		return v * 12.92
	}
	return 1.055*math.Pow(v, 1/2.4) - .055
}

// oklab converts to Björn Ottosson's Oklab, whose lightness and hue follow
// the eye far better than HSV's.
func (c rgbf) oklab() [3]float64 {
	r, g, b := srgbToLinear(c[0]), srgbToLinear(c[1]), srgbToLinear(c[2])
	l := math.Cbrt(.4122214708*r + .5363325363*g + .0514459929*b)
	m := math.Cbrt(.2119034982*r + .6806995451*g + .1073969566*b)
	s := math.Cbrt(.0883024619*r + .2817188376*g + .6299787005*b)
	return [3]float64{
		.2104542553*l + .7936177850*m - .0040720468*s,
		1.9779984951*l - 2.4285922050*m + .4505937099*s,
		.0259040371*l + .7827717662*m - .8086757660*s,
	}
}

// fromOklab converts back, easing chroma down until the colour fits sRGB.
func fromOklab(lab [3]float64) rgbf {
	conv := func(k float64) (rgbf, bool) {
		a, b := lab[1]*k, lab[2]*k
		l := math.Pow(lab[0]+.3963377774*a+.2158037573*b, 3)
		m := math.Pow(lab[0]-.1055613458*a-.0638541728*b, 3)
		s := math.Pow(lab[0]-.0894841775*a-1.2914855480*b, 3)
		lin := rgbf{
			4.0767416621*l - 3.3077115913*m + .2309699292*s,
			-1.2684380046*l + 2.6097574011*m - .3413193965*s,
			-.0041960863*l - .7034186147*m + 1.7076147010*s,
		}
		fits := true
		for i, v := range lin {
			if v < -.001 || v > 1.001 {
				fits = false
			}
			lin[i] = linearToSRGB(min(1, max(0, v)))
		}
		return lin, fits
	}
	if c, ok := conv(1); ok {
		return c
	}
	lo, hi := 0.0, 1.0
	for range 12 {
		mid := (lo + hi) / 2
		if _, ok := conv(mid); ok {
			lo = mid
		} else {
			hi = mid
		}
	}
	c, _ := conv(lo)
	return c
}

// artColors is a small copy of the art, taken before any layer paints on
// it, that colours are picked from.
type artColors struct {
	tint TintLayer
	// foot is where the bottom shade band starts, as a share of the height.
	foot float64
	// luma is the art's average brightness.
	luma float64
	px   [artRows][artCols]rgbf
}

const artCols, artRows = 48, 72

// neutralArt stands in for the colour of art that has none.
var neutralArt = rgbf{.18, .31, .47}

func readArtColors(img *image.RGBA, tint *TintLayer) *artColors {
	out := &artColors{tint: defaultTintLayer(), foot: .5}
	if tint != nil {
		out.tint = *tint
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return out
	}
	for r := range artRows {
		y0, y1 := r*h/artRows, max(r*h/artRows+1, (r+1)*h/artRows)
		for c := range artCols {
			x0, x1 := c*w/artCols, max(c*w/artCols+1, (c+1)*w/artCols)
			var sum [3]int
			for y := y0; y < y1; y++ {
				i := img.PixOffset(b.Min.X+x0, b.Min.Y+y)
				for range x1 - x0 {
					sum[0] += int(img.Pix[i])
					sum[1] += int(img.Pix[i+1])
					sum[2] += int(img.Pix[i+2])
					i += 4
				}
			}
			n := float64((y1-y0)*(x1-x0)) * 255
			p := rgbf{float64(sum[0]) / n, float64(sum[1]) / n, float64(sum[2]) / n}
			out.px[r][c] = p
			out.luma += p.luma() / (artRows * artCols)
		}
	}
	return out
}

func angleBetween(a, b float64) float64 {
	d := math.Mod(math.Abs(a-b), 2*math.Pi)
	return min(d, 2*math.Pi-d)
}

// pair picks the art's leading colour between rows from and to (fractions
// of the height), and a second when another hue is nearly as strong. The
// two come back left to right, as they lie in the art.
//
// Each sample votes for its Oklab hue with the root of its chroma, so a
// large soft area beats a small loud one; the colour is then the average
// around the winning hue, weighted to its most colourful samples.
//
// lean favours one end of the rows: samples count from nothing at the far
// end to fully at the bottom (lean > 0) or the top (lean < 0).
func (a *artColors) pair(from, to, lean float64) (rgbf, rgbf) {
	if a.tint.Source != "auto" {
		c := toRGBF(parseHexAccent(a.tint.Source))
		return c, c
	}
	r0 := min(artRows-1, max(0, int(math.Floor(from*artRows))))
	r1 := min(artRows, max(r0+1, int(math.Ceil(to*artRows))))
	type vote struct {
		c                   rgbf
		x, hue, chroma, amt float64
	}
	votes := make([]vote, 0, (r1-r0)*artCols)
	for r := r0; r < r1; r++ {
		share := 1.0
		if depth := (float64(r-r0) + .5) / float64(r1-r0); lean > 0 {
			share = depth
		} else if lean < 0 {
			share = 1 - depth
		}
		for x := range artCols {
			c := a.px[r][x]
			lab := c.oklab()
			chroma := math.Hypot(lab[1], lab[2])
			if chroma > .02 {
				votes = append(votes, vote{c, float64(x), math.Atan2(lab[2], lab[1]), chroma, math.Sqrt(chroma-.02) * share})
			}
		}
	}
	// Under a hundredth of the area in colour reads as black and white.
	if len(votes)*100 < (r1-r0)*artCols {
		return neutralArt, neutralArt
	}
	const steps = 120
	const spread, window, apart = .25, .35, .4
	var fine [steps]float64
	for _, v := range votes {
		fine[(int(math.Floor(v.hue/(2*math.Pi)*steps+.5))%steps+steps)%steps] += v.amt
	}
	var score [steps]float64
	for i := range steps {
		for j := range steps {
			d := angleBetween(float64(i-j)*2*math.Pi/steps, 0)
			score[i] += fine[j] * math.Exp(-d*d/(2*spread*spread))
		}
	}
	hueOf := func(i int) float64 { return float64(i) * 2 * math.Pi / steps }
	first, second := 0, -1
	for i, s := range score {
		if s > score[first] {
			first = i
		}
	}
	for i, s := range score {
		if angleBetween(hueOf(i), hueOf(first)) > apart && s >= .7*score[first] && (second < 0 || s > score[second]) {
			second = i
		}
	}
	pick := func(i, other int) (rgbf, float64, bool) {
		var sum rgbf
		var x, w float64
		for _, v := range votes {
			d := angleBetween(v.hue, hueOf(i))
			if d >= window || (other >= 0 && d >= angleBetween(v.hue, hueOf(other))) {
				continue
			}
			k := v.amt * v.chroma * v.chroma
			for c := range sum {
				sum[c] += v.c[c] * k
			}
			x += v.x * k
			w += k
		}
		if w == 0 {
			return neutralArt, 0, false
		}
		for c := range sum {
			sum[c] /= w
		}
		return sum, x / w, true
	}
	if a.tint.Flat {
		second = -1
	}
	c1, x1, ok := pick(first, second)
	if !ok || second < 0 {
		return c1, c1
	}
	c2, x2, ok := pick(second, first)
	// A second hue that is barely a colour beside the first is shadow.
	if !ok || chromaOf(c2) < .65*chromaOf(c1) {
		return c1, c1
	}
	if x2 < x1 {
		c1, c2 = c2, c1
	}
	return c1, c2
}

// shades is pair as a shade band paints it. Art counts by how strongly the
// band covers it.
func (a *artColors) shades(from, to float64) (rgbf, rgbf) {
	lean := 1.0
	if from == 0 {
		lean = -1
	}
	if a.tint.Region == "whole" {
		from, to, lean = 0, 1, 0
	}
	l, r := a.pair(from, to, lean)
	return a.shade(l), a.shade(r)
}

// shade darkens a picked colour until light text reads on it.
func (a *artColors) shade(c rgbf) rgbf {
	const brightest = .475
	lab := c.oklab()
	switch a.tint.Style {
	case "exact":
		return c
	case "muted":
		k := .45
		if chroma := math.Hypot(lab[1], lab[2]); chroma*k > .066 {
			k = .066 / chroma
		}
		lab[0], lab[1], lab[2] = .238+.122*lab[0], lab[1]*k, lab[2]*k
	default:
		// On a poster darker than the colour itself the band would look
		// lit, so it is eased down with the poster.
		ease := 1.0
		if l := c.luma(); l > 0 {
			ease = min(1, .85+.11*a.luma/l)
		}
		lab[0] = min(lab[0]*ease, brightest) * a.tint.Lightness
		lab[1] *= a.tint.Saturation
		lab[2] *= a.tint.Saturation
	}
	return fromOklab(lab)
}

// leading picks the poster's one identity colour, for glass and the sash:
// the largest group of near-identical colourful samples. A flat green hill
// beats a sky that drifts through three hues.
func (a *artColors) leading() rgbf {
	if a.tint.Source != "auto" {
		return toRGBF(parseHexAccent(a.tint.Source))
	}
	const cell = .05
	type sample struct {
		c   rgbf
		lab [3]float64
		w   float64
	}
	samples := make([]sample, 0, artRows*artCols)
	cells := map[[3]int]float64{}
	key := func(lab [3]float64) [3]int {
		return [3]int{int(math.Round(lab[0] / cell)), int(math.Round(lab[1] / cell)), int(math.Round(lab[2] / cell))}
	}
	for r := range a.px {
		for _, c := range a.px[r] {
			hi, lo := c.maxMin()
			s := sample{c: c, lab: c.oklab(), w: .02}
			if hi > 0 {
				s.w += math.Pow((hi-lo)/hi, 1.5)
			}
			// Near-black pixels read as fully saturated on a rounding error
			// of colour, so dark samples count for less.
			s.w *= min(1, hi/.6)
			samples = append(samples, s)
			cells[key(s.lab)] += s.w
		}
	}
	var best [3]int
	top := -1.0
	for k, w := range cells {
		if w > top || (w == top && (k[0] < best[0] || (k[0] == best[0] && (k[1] < best[1] || (k[1] == best[1] && k[2] < best[2]))))) {
			best, top = k, w
		}
	}
	centre := [3]float64{float64(best[0]) * cell, float64(best[1]) * cell, float64(best[2]) * cell}
	for range 8 {
		var lab [3]float64
		var w float64
		for _, s := range samples {
			d := math.Sqrt(sq(s.lab[0]-centre[0]) + sq(s.lab[1]-centre[1]) + sq(s.lab[2]-centre[2]))
			if d >= cell {
				continue
			}
			w += s.w
			for i := range lab {
				lab[i] += s.lab[i] * s.w
			}
		}
		if w == 0 {
			break
		}
		for i := range lab {
			centre[i] = lab[i] / w
		}
	}
	// The colour itself is the plain average a little wider around that
	// centre, so the art's own shading of it is kept.
	var out rgbf
	n := 0.0
	for _, s := range samples {
		if math.Sqrt(sq(s.lab[0]-centre[0])+sq(s.lab[1]-centre[1])+sq(s.lab[2]-centre[2])) < 2*cell {
			for i := range out {
				out[i] += s.c[i]
			}
			n++
		}
	}
	for i := range out {
		out[i] /= max(1, n)
	}
	return out
}

func chromaOf(c rgbf) float64 {
	lab := c.oklab()
	return math.Hypot(lab[1], lab[2])
}

func sq(v float64) float64 { return v * v }

// glassColor is the plate colour of a glass tone. Dark text sits on "soft"
// and "vivid", so both are light.
func (a *artColors) glassColor(tone string, saturation float64) rgbf {
	c := a.leading()
	hi, lo := c.maxMin()
	sat := 0.0
	if hi > 0 {
		sat = (hi - lo) / hi
	}
	// Art that is nearly grey gives nearly grey glass, not a guessed hue.
	trust := min(1, max(0, (hi-lo-.065)/.105))
	at := func(value, s float64) rgbf {
		s = min(1, s*saturation)
		if hi == lo {
			return rgbf{value, value, value}
		}
		var out rgbf
		for i := range out {
			out[i] = value * (1 - s*(hi-c[i])/(hi-lo))
		}
		return out
	}
	if tone == "vivid" {
		out := at(max(hi, .847), sat*trust)
		// Lighten until black text has a contrast of 7.5 to 1.
		const enough = 7.5*.05 - .05
		if out.luminance() < enough {
			l, h := 0.0, 1.0
			for range 12 {
				if m := (l + h) / 2; out.mix(rgbf{1, 1, 1}, m).luminance() < enough {
					l = m
				} else {
					h = m
				}
			}
			out = out.mix(rgbf{1, 1, 1}, h)
		}
		return out
	}
	return at(.757+.243*hi, min(.6, .69*sat*trust))
}

// usesArtColor reports whether any part takes its colour from the art.
func (l *DesignLayers) usesArtColor() bool {
	poster := func(b *ShadeBand) bool { return b != nil && b.Tint == "poster" }
	return poster(l.TopShade) || poster(l.BottomShade) || (l.Sash != nil && l.Sash.Fill == "poster") ||
		(l.Notch != nil && l.Notch.Style == "frosted") ||
		(l.Info != nil && l.Info.Plate != nil && l.Info.Plate.Style == "frosted")
}
