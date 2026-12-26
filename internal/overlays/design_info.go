package overlays

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/overlays/posterink"

	"golang.org/x/image/vector"
)

// InfoLine is the ratings layer drawn as one line of genre, year and score.
// "minimalist" sets the fields apart with separators, right-aligned or
// centred; "clean" prints one centred label ("Drama ★ 86"); "ratingBar"
// prints a centred "Drama · 2025" over a bar filled to the score; "bar"
// prints a centred "2025 · Drama · ★ 86" on a plate across the poster.
type InfoLine struct {
	compactOriginal bool
	Kind            string `json:"kind"`
	// Fields lists what the line prints, in order: "genre", "year", "rating".
	Fields []string `json:"fields"`
	// ScoreAs "color" prints no score: the separator between genre and year
	// takes the score's palette colour instead. Default "number".
	ScoreAs string `json:"scoreAs,omitempty"`
	// Separator goes between fields: "pip" (a rounded bar) or "bullet".
	Separator string `json:"separator,omitempty"`
	// ScoreMark goes before the score: "star", "pip", "bullet", "pipStar" or
	// "bulletStar" (the separator, then a ★ by the number).
	ScoreMark string `json:"scoreMark,omitempty"`
	// Size is the font size as a fraction of the poster width.
	Size float64 `json:"size"`
	// X is the minimalist line's right margin as a fraction of the width.
	// Y is, as a fraction of the height, the top of a minimalist line or
	// the centre of a clean or ratingBar label.
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Center bool    `json:"center,omitempty"`
	// Color is the text colour, #rrggbb; on a plate, empty suits the plate.
	Color   string `json:"color,omitempty"`
	OutOf10 bool   `json:"outOf10,omitempty"`
	// Palette colours scores, lowest band first.
	Palette []ScoreBand `json:"palette,omitempty"`
	// Bar is the ratingBar's score bar.
	Bar *ScoreBar `json:"bar,omitempty"`
	// Plate is the "bar" kind's body across the poster's foot.
	Plate *BarPlate `json:"plate,omitempty"`
}

// BarPlate is a plate from side to side of the poster. Height and Bottom,
// the gap under it, are fractions of the poster's height.
type BarPlate struct {
	Plate
	Height float64 `json:"height"`
	Bottom float64 `json:"bottom,omitempty"`
}

// ScoreBand colours scores from From (0–100) up to the next band. A score
// bar runs from Color to End.
type ScoreBand struct {
	From  int    `json:"from"`
	Color string `json:"color"`
	End   string `json:"end,omitempty"`
}

// ScoreBar is a rounded track 70/500 of the width in from each side,
// filled from the left to the score.
type ScoreBar struct {
	// Bottom is the gap under the bar as a fraction of the height.
	Bottom float64    `json:"bottom"`
	Glow   *ScoreGlow `json:"glow,omitempty"`
	// Edge runs the bar from side to side as a deeper strip.
	Edge bool `json:"edge,omitempty"`
}

// ScoreGlow haloes the filled bar from Threshold up.
type ScoreGlow struct {
	Threshold int     `json:"threshold"`
	Blur      float64 `json:"blur"` // pixels on a 500-wide poster
	Alpha     int     `json:"alpha"`
	Color     string  `json:"color,omitempty"` // "" white, "match", or #rrggbb
}

const infoDefaultColor = "#ebebeb"
const labelDefaultColor = "#c8c8c8"

// noScoreColor marks a score-coloured separator on a title with no score.
var noScoreColor = color.NRGBA{175, 175, 175, 255}

// PrestigeScorePalette runs grey, bronze, silver, gold.
var PrestigeScorePalette = []ScoreBand{
	{0, "#8c8c94", "#5a5a62"}, {50, "#d27832", "#965019"}, {70, "#dae0f0", "#9ba5c3"}, {85, "#ffd23c", "#c89619"},
}

func normalizeInfoLine(v *InfoLine) {
	v.Kind = strings.TrimSpace(v.Kind)
	if v.ScoreAs == "" {
		v.ScoreAs = "number"
	}
	if v.Separator == "" {
		v.Separator = "pip"
	}
	if v.ScoreMark == "" {
		v.ScoreMark = "star"
	}
	if v.Kind == "bar" {
		if v.Plate == nil {
			v.Plate = &BarPlate{}
		}
		if v.Plate.Height == 0 {
			v.Plate.Height = .08
		}
		normalizePlate(&v.Plate.Plate, .85)
	} else if v.Color == "" {
		v.Color = infoDefaultColor
		if v.Kind != "minimalist" {
			v.Color = labelDefaultColor
		}
	}
	v.Color = strings.ToLower(v.Color)
	if len(v.Palette) == 0 {
		v.Palette = slices.Clone(PrestigeScorePalette)
	}
}

func validateInfoLine(v *InfoLine) error {
	if v.Kind != "minimalist" && v.Kind != "clean" && v.Kind != "ratingBar" && v.Kind != "bar" {
		return errors.New("info line kind is not supported")
	}
	if b := v.Bar; b != nil {
		if v.Kind != "ratingBar" || !inRange(b.Bottom, 0, .5) {
			return errors.New("score bar is out of range")
		}
		if g := b.Glow; g != nil && (g.Threshold < 0 || g.Threshold > 100 || !inRange(g.Blur, 0, 50) ||
			g.Alpha < 0 || g.Alpha > 255 || (g.Color != "" && g.Color != "match" && !validHex(g.Color))) {
			return errors.New("score glow is out of range")
		}
	}
	if p := v.Plate; (p != nil) != (v.Kind == "bar") {
		return errors.New("a plate goes with the bar line")
	} else if p != nil {
		if !inRange(p.Height, .04, .2) || !inRange(p.Bottom, 0, .1) {
			return errors.New("bar is out of range")
		}
		if err := validatePlate(&p.Plate); err != nil {
			return err
		}
	}
	if len(v.Fields) == 0 || len(v.Fields) > 3 {
		return errors.New("info line needs one to three fields")
	}
	seen := map[string]bool{}
	for _, f := range v.Fields {
		if (f != "genre" && f != "year" && f != "rating") || seen[f] {
			return fmt.Errorf("info line field %q is not valid", f)
		}
		seen[f] = true
	}
	if (v.ScoreAs != "number" && v.ScoreAs != "color") || (v.Separator != "pip" && v.Separator != "bullet") ||
		!slices.Contains([]string{"star", "pip", "bullet", "pipStar", "bulletStar"}, v.ScoreMark) {
		return errors.New("info line style is not valid")
	}
	if !inRange(v.Size, .01, .5) || !inRange(v.X, 0, 1) || !inRange(v.Y, 0, 1) ||
		(!validHex(v.Color) && (v.Kind != "bar" || v.Color != "")) {
		return errors.New("info line position is out of range")
	}
	if len(v.Palette) > 12 {
		return errors.New("score palette has too many bands")
	}
	for i, b := range v.Palette {
		if b.From < 0 || b.From > 100 || !validHex(b.Color) || (b.End != "" && !validHex(b.End)) ||
			(i > 0 && b.From <= v.Palette[i-1].From) {
			return errors.New("score palette is not valid")
		}
	}
	return nil
}

func validHex(s string) bool {
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	for _, c := range s[1:] {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}

func scoreBandColor(p []ScoreBand, score int) color.NRGBA {
	c, _ := scoreBandEnds(p, score)
	return c
}

// scoreBandEnds is the band's colour and its far end's.
func scoreBandEnds(p []ScoreBand, score int) (color.NRGBA, color.NRGBA) {
	c, e := noScoreColor, noScoreColor
	for _, b := range p {
		if score >= b.From {
			c = parseHexAccent(b.Color)
			e = c
			if b.End != "" {
				e = parseHexAccent(b.End)
			}
		}
	}
	return c, e
}

type infoSegment struct {
	text string
	sep  string // "", "field", "scoreField" (score colour), "rating"
}

// infoSegments lists the line's printed segments, each with the role of
// the separator before it.
func infoSegments(v *InfoLine, genre string, year int, score int) []infoSegment {
	fields := posterink.Fields{Genre: genre, Year: year}
	if v.ScoreAs == "number" && score > 0 {
		fields.Score = scoreText(score, v.OutOf10)
	}
	order := make([]posterink.FieldPart, 0, len(v.Fields))
	for _, name := range v.Fields {
		switch name {
		case "genre":
			order = append(order, posterink.FieldPart{Field: posterink.Genre})
		case "year":
			order = append(order, posterink.FieldPart{Field: posterink.Year})
		case "rating":
			order = append(order, posterink.FieldPart{Field: posterink.Score})
		}
	}
	line := posterink.InfoSegments(fields, order, false)
	segments := make([]infoSegment, len(line))
	for i, part := range line {
		segments[i].text = part.Text
		if i > 0 {
			segments[i].sep = "field"
		}
		if part.Field == posterink.Score {
			if i > 0 {
				segments[i].sep = "rating"
			}
			star := strings.HasSuffix(v.ScoreMark, "Star") || i == 0 && len(line) > 1 && v.ScoreMark == "star"
			if star {
				segments[i].text = "★ " + part.Text
			}
		} else if i > 0 && v.ScoreAs == "color" && line[i-1].Field != posterink.Score {
			segments[i].sep = "scoreField"
		}
	}
	return segments
}

// sepGlyph is the text a separator draws, or "" for the pip bar.
func (v *InfoLine) sepGlyph(role string) string {
	style := v.Separator
	if role == "rating" {
		style = v.ScoreMark
	}
	switch style {
	case "bullet", "bulletStar":
		return "•"
	case "star":
		return "★"
	}
	return ""
}

func (s *Service) paintInfoLine(dst *image.RGBA, l *DesignLayers, genre string, year int, score int) error {
	switch l.Info.Kind {
	case "clean", "ratingBar":
		return s.paintInfoLabel(dst, l, genre, year, score)
	}
	v := l.Info
	b := dst.Bounds()
	W, H := float64(b.Dx()), float64(b.Dy())
	size := math.Floor(W * v.Size)
	if size < 1 {
		return nil
	}
	lt, err := s.labelText(l, size)
	if err != nil {
		return err
	}
	segs := infoSegments(v, genre, year, score)
	if len(segs) == 0 {
		return nil
	}
	top := math.RoundToEven(H * v.Y)
	right := W - math.Floor(W*v.X)
	gap := math.Floor(size * .55)
	pipW := max(4, math.Floor(size*.18))
	pipH := math.Floor(size * 1.4)
	pipCY := math.RoundToEven(top + size*.6)
	sepWidth := func(role string) float64 {
		if g := v.sepGlyph(role); g != "" {
			return lt.width(g)
		}
		return pipW
	}
	advances, spaces := make([]int, len(segs)), make([]int, len(segs))
	for i, segment := range segs {
		advances[i] = int(lt.width(segment.text))
		if segment.sep != "" {
			spaces[i] = int(2*gap + sepWidth(segment.sep))
		}
	}
	positions := posterink.PlaceMeasuredLine(advances, spaces, int(right), W/2, v.Center)
	ink := parseHexAccent(v.Color)
	ink.A = 255
	for i := len(segs) - 1; i >= 0; i-- {
		segment := segs[i]
		x := float64(positions[i])
		lt.draw(dst, x, top, segment.text, ink)
		if segment.sep == "" {
			continue
		}
		sepX := x - gap - sepWidth(segment.sep)
		fill := ink
		if segment.sep == "scoreField" {
			fill = noScoreColor
			if score > 0 {
				fill = scoreBandColor(v.Palette, score)
			}
		}
		if glyph := v.sepGlyph(segment.sep); glyph != "" {
			lt.draw(dst, sepX, top, glyph, fill)
		} else {
			x0, y0 := int(sepX), int(pipCY-pipH/2)
			r := math.RoundToEven(max(1, math.Floor(pipW/2)))
			paintPill(dst, image.Rect(x0, y0, x0+int(pipW), y0+int(pipH)).Add(b.Min), r, fill)
		}
	}
	return nil
}

// paintPill fills a rounded rectangle with exact area coverage.
func paintPill(dst *image.RGBA, rect image.Rectangle, radius float64, c color.NRGBA) {
	w, h := float64(rect.Dx()), float64(rect.Dy())
	if w <= 0 || h <= 0 {
		return
	}
	r := math.Min(radius, math.Min(w/2, h/2))
	z := vector.NewRasterizer(rect.Dx(), rect.Dy())
	const k = 0.5522847498 // cubic Bézier circle constant
	kr := float32(k * r)
	fw, fh, fr := float32(w), float32(h), float32(r)
	z.MoveTo(fr, 0)
	z.LineTo(fw-fr, 0)
	z.CubeTo(fw-fr+kr, 0, fw, fr-kr, fw, fr)
	z.LineTo(fw, fh-fr)
	z.CubeTo(fw, fh-fr+kr, fw-fr+kr, fh, fw-fr, fh)
	z.LineTo(fr, fh)
	z.CubeTo(fr-kr, fh, 0, fh-fr+kr, 0, fh-fr)
	z.LineTo(0, fr)
	z.CubeTo(0, fr-kr, fr-kr, 0, fr, 0)
	z.ClosePath()
	mask := image.NewAlpha(image.Rect(0, 0, rect.Dx(), rect.Dy()))
	z.Draw(mask, mask.Bounds(), image.Opaque, image.Point{})
	draw.DrawMask(dst, rect, image.NewUniform(c), image.Point{}, mask, image.Point{}, draw.Over)
}

func scoreText(score int, outOf10 bool) string {
	switch {
	case !outOf10:
		return fmt.Sprint(score)
	case score >= 100:
		return "10"
	}
	return fmt.Sprintf("%.1f", float64(score)/10)
}

// infoLabel is the clean or ratingBar label's text.
func infoLabel(v *InfoLine, genre string, year int, score int) string {
	if v.Kind == "ratingBar" || v.Kind == "bar" {
		var parts []string
		for _, f := range v.Fields {
			switch {
			case f == "genre" && genre != "":
				parts = append(parts, genre)
			case f == "year" && year > 0:
				parts = append(parts, fmt.Sprint(year))
			case f == "rating" && v.Kind == "bar" && score > 0:
				parts = append(parts, "★ "+scoreText(score, v.OutOf10))
			}
		}
		return strings.Join(parts, " · ")
	}
	showGenre := genre != "" && slices.Contains(v.Fields, "genre")
	if score <= 0 || !slices.Contains(v.Fields, "rating") {
		if showGenre {
			return genre
		}
		return ""
	}
	star := "★ " + scoreText(score, v.OutOf10)
	switch {
	case !showGenre:
		return star
	case slices.Index(v.Fields, "rating") < slices.Index(v.Fields, "genre"):
		return star + " · " + genre
	}
	return genre + " " + star
}

// paintInfoLabel draws a clean or ratingBar label centred across the
// poster on its line, shrunk to fit 92% of the width, and the score bar.
func (s *Service) paintInfoLabel(dst *image.RGBA, l *DesignLayers, genre string, year int, score int) error {
	v := l.Info
	b := dst.Bounds()
	W, H := float64(b.Dx()), float64(b.Dy())
	if text := infoLabel(v, genre, year, score); text != "" {
		size := math.Floor(W * v.Size)
		lt, err := s.labelText(l, size)
		if err != nil {
			return err
		}
		if lt.width(text) > W*.92 {
			size, err = posterink.FitMeasuredLabel(size, W*.92, func(candidate float64) (float64, error) {
				face, err := s.labelText(l, candidate)
				if err != nil {
					return 0, err
				}
				return face.width(text), nil
			})
			if err != nil {
				return err
			}
			lt, err = s.labelText(l, size)
			if err != nil {
				return err
			}
		}
		x0, x1 := lt.inkSpan(text)
		asc, desc := float64(lt.ascent), lt.descent()
		tx := W/2 - (x1-x0)/2 - x0
		ty := H*v.Y - (asc+desc)/2 - desc + math.Floor(asc*.22) - math.Floor(size*.10)
		ink := parseHexAccent(v.Color)
		if v.compactOriginal {
			padding := math.Max(3, size*.6)
			centre := H * v.Y
			halfHeight := math.Max(4, size*.73)
			rect := image.Rect(
				int(math.Floor(tx+x0-padding)), int(math.Floor(centre-halfHeight)),
				int(math.Ceil(tx+x1+padding)), int(math.Ceil(centre+halfHeight)),
			).Add(b.Min).Intersect(b)
			rounded(dst, rect, rect.Dy()/2, color.NRGBA{R: 16, G: 19, B: 25, A: 232})
			ink = color.NRGBA{R: 247, G: 248, B: 250, A: 255}
		}
		lt.draw(dst, tx, ty, text, ink)
	}
	if v.Kind == "ratingBar" && v.Bar != nil && score > 0 && slices.Contains(v.Fields, "rating") {
		if v.Bar.Edge {
			paintEdgeBar(dst, v, score)
		} else {
			paintScoreBar(dst, v, score)
		}
	}
	return nil
}

// paintScoreBar draws the track, the fill from the band's colour to its
// far end (softened 10% toward white), a highlight and the glow.
func paintScoreBar(dst *image.RGBA, v *InfoLine, score int) {
	b := dst.Bounds()
	W, H := b.Dx(), b.Dy()
	score = min(100, max(0, score))
	barH := max(8, int(math.RoundToEven(float64(H)*.012)))
	side := int(math.RoundToEven(70 * float64(W) / 500))
	x0, x1 := side, W-side
	y1 := H - int(float64(H)*v.Bar.Bottom)
	y0 := y1 - barH
	barW := x1 - x0
	fillW := int(float64(barW) * float64(score) / 100)
	radius := min(barH/2, int(math.RoundToEven(8*float64(W)/500)))
	at := func(x, y int) image.Point { return image.Pt(x, y).Add(b.Min) }

	track := pillCoverage(barW, barH, float64(radius))
	for y := range barH {
		for x := range barW {
			a := int(track.Pix[y*track.Stride+x]) * 45 / 255
			blendStraight(dst, at(x0+x, y0+y), color.NRGBA{255, 255, 255, 255}, a)
		}
	}
	if fillW <= 0 {
		return
	}
	left, right := scoreBandEnds(v.Palette, score)
	soften := func(c color.NRGBA) color.NRGBA {
		f := func(v uint8) uint8 { return uint8(float64(v)*.9 + 255*.1) }
		return color.NRGBA{f(c.R), f(c.G), f(c.B), 255}
	}
	left, right = soften(left), soften(right)
	var mask *image.Alpha
	if score >= 99 {
		mask = pillCoverage(fillW, barH, float64(radius))
	} else {
		mask = pillCoverage(fillW+radius, barH, float64(radius))
	}
	for x := range fillW {
		t := 0.0
		if fillW > 1 {
			t = float64(x) / float64(fillW-1)
		}
		mix := func(a, b uint8) uint8 { return uint8(float64(a)*(1-t) + float64(b)*t) }
		c := color.NRGBA{mix(left.R, right.R), mix(left.G, right.G), mix(left.B, right.B), 255}
		for y := range barH {
			m := int(mask.Pix[y*mask.Stride+x])
			// Pasted through the mask onto clear, then laid over the art.
			pc := color.NRGBA{uint8((int(c.R)*m + 127) / 255), uint8((int(c.G)*m + 127) / 255), uint8((int(c.B)*m + 127) / 255), 255}
			a := (220*m + 127) / 255
			if m > 0 {
				pc = color.NRGBA{uint8(min(255, int(pc.R)*255/m)), uint8(min(255, int(pc.G)*255/m)), uint8(min(255, int(pc.B)*255/m)), 255}
			}
			blendStraight(dst, at(x0+x, y0+y), pc, a)
		}
	}
	for x := radius; x <= fillW-1; x++ {
		blendStraight(dst, at(x0+x, y0+1), color.NRGBA{255, 255, 255, 255}, 60)
	}
	g := v.Bar.Glow
	if g == nil || score < g.Threshold || g.Alpha <= 0 {
		return
	}
	blur := g.Blur * float64(W) / 500
	expand := int(math.Round(blur * 2))
	gc := color.NRGBA{255, 255, 255, 255}
	switch {
	case g.Color == "match":
		gc = color.NRGBA{uint8((int(left.R) + int(right.R)) / 2), uint8((int(left.G) + int(right.G)) / 2), uint8((int(left.B) + int(right.B)) / 2), 255}
	case validHex(g.Color):
		gc = parseHexAccent(g.Color)
	}
	glow := image.Rect(x0, y0, x0+fillW+1, y1+1).Inset(-expand)
	pad := int(math.Ceil(blur*3)) + 2
	patch := glow.Inset(-pad).Intersect(image.Rect(0, 0, W, H))
	if patch.Empty() {
		return
	}
	gw, gh := patch.Dx(), patch.Dy()
	alpha := make([]float64, gw*gh)
	r := float64(radius + expand)
	fillBounds := glow.Intersect(patch)
	for y := fillBounds.Min.Y; y < fillBounds.Max.Y; y++ {
		for x := fillBounds.Min.X; x < fillBounds.Max.X; x++ {
			if insideRoundRect(x, y, glow.Min.X, glow.Min.Y, glow.Max.X-1, glow.Max.Y-1, r) {
				alpha[(y-patch.Min.Y)*gw+x-patch.Min.X] = float64(g.Alpha)
			}
		}
	}
	alpha = boxGaussianBlur(alpha, gw, gh, blur)
	for y := range gh {
		for x := range gw {
			if a := int(math.Round(alpha[y*gw+x])); a > 0 {
				blendStraight(dst, at(patch.Min.X+x, patch.Min.Y+y), gc, a)
			}
		}
	}
}

// insideRoundRect reports whether pixel (x, y) falls in the inclusive
// rectangle with corners rounded to r, drawn without antialiasing.
func insideRoundRect(x, y, x0, y0, x1, y1 int, r float64) bool {
	cx, cy := float64(x), float64(y)
	ex, ey := 0.0, 0.0
	switch {
	case cx < float64(x0)+r:
		ex = float64(x0) + r - cx
	case cx > float64(x1)-r:
		ex = cx - (float64(x1) - r)
	}
	switch {
	case cy < float64(y0)+r:
		ey = float64(y0) + r - cy
	case cy > float64(y1)-r:
		ey = cy - (float64(y1) - r)
	}
	return ex*ex+ey*ey <= r*r+.5
}

// pillCoverage is a w×h rounded rectangle's exact coverage mask.
func pillCoverage(w, h int, radius float64) *image.Alpha {
	out := image.NewAlpha(image.Rect(0, 0, w, h))
	if w <= 0 || h <= 0 {
		return out
	}
	tmp := image.NewRGBA(image.Rect(0, 0, w, h))
	paintPill(tmp, tmp.Bounds(), radius, color.NRGBA{255, 255, 255, 255})
	for i := range out.Pix {
		out.Pix[i] = tmp.Pix[i*4+3]
	}
	return out
}

// blendStraight lays colour c at alpha a (0–255) over a pixel.
func blendStraight(dst *image.RGBA, p image.Point, c color.NRGBA, a int) {
	if a <= 0 || !p.In(dst.Bounds()) {
		return
	}
	i := dst.PixOffset(p.X, p.Y)
	for k, v := range [3]uint8{c.R, c.G, c.B} {
		dst.Pix[i+k] = uint8((int(v)*a + int(dst.Pix[i+k])*(255-a) + 127) / 255)
	}
	dst.Pix[i+3] = uint8(a + (int(dst.Pix[i+3])*(255-a)+127)/255)
}

// boxGaussianBlur approximates a Gaussian of the given radius with three
// box blurs whose fractional width matches its variance, edges repeating.
func boxGaussianBlur(src []float64, w, h int, radius float64) []float64 {
	if radius <= 0 {
		return src
	}
	const passes = 3
	sigma2 := radius * radius / passes
	L := math.Sqrt(12*sigma2 + 1)
	l := math.Floor((L - 1) / 2)
	a := (2*l + 1) * (l*(l+1) - 3*sigma2) / (6 * (sigma2 - (l+1)*(l+1)))
	r := l + a
	line := func(get func(int) float64, set func(int, float64), n int) {
		ri := int(r)
		frac := r - float64(ri)
		norm := 2*r + 1
		buf := make([]float64, n)
		for i := range n {
			buf[i] = get(i)
		}
		at := func(i int) float64 { return buf[min(max(i, 0), n-1)] }
		for i := range n {
			sum := 0.0
			for k := -ri; k <= ri; k++ {
				sum += at(i + k)
			}
			sum += frac * (at(i-ri-1) + at(i+ri+1))
			set(i, sum/norm)
		}
	}
	out := append([]float64(nil), src...)
	for range passes {
		for y := range h {
			line(func(i int) float64 { return out[y*w+i] }, func(i int, v float64) { out[y*w+i] = v }, w)
		}
	}
	for range passes {
		for x := range w {
			line(func(i int) float64 { return out[i*w+x] }, func(i int, v float64) { out[i*w+x] = v }, h)
		}
	}
	return out
}

// paintBarLine draws the "bar" kind: its plate across the poster and the
// line centred on it. under is the poster below, for frosted glass.
func (s *Service) paintBarLine(dst, under *image.RGBA, l *DesignLayers, art *artColors, genre string, year, score int) error {
	v, p := l.Info, l.Info.Plate
	b := dst.Bounds()
	W, H := float64(b.Dx()), float64(b.Dy())
	k := W / 500
	y1 := b.Max.Y - int(math.Round(p.Bottom*H))
	rect := image.Rect(b.Min.X, y1-int(math.Round(p.Height*H)), b.Max.X, y1)
	fill, ink := p.glassFill(art)
	var soft *softened
	if p.Style == "frosted" {
		soft = soften(under, rect, 20*k)
	} else {
		ink = color.NRGBA{212, 213, 220, 245}
	}
	trim, trimmed := p.trim()
	lip := max(1, int(math.Round(3*k)))
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		i := dst.PixOffset(b.Min.X, y)
		for x := range b.Dx() {
			switch {
			case soft != nil:
				layPixel(dst, i+x*4, soft.at(b.Min.X+x, y).mix(fill((float64(x)+.5)/W), p.Glass.Opacity), 1)
			case trimmed && y < rect.Min.Y+lip:
				layPixel(dst, i+x*4, toRGBF(trim), .94)
			default:
				layPixel(dst, i+x*4, rgbf{12. / 255, 12. / 255, 12. / 255}, .85)
			}
		}
	}
	text := infoLabel(v, genre, year, score)
	if text == "" {
		return nil
	}
	size := math.Floor(W * v.Size)
	lt, err := s.labelText(l, size)
	if err != nil {
		return err
	}
	for lt.width(text) > W*.92 && size > 6 {
		size--
		if lt, err = s.labelText(l, size); err != nil {
			return err
		}
	}
	if v.Color != "" {
		ink = parseHexAccent(v.Color)
	}
	left, right := lt.inkSpan(text)
	asc, desc := float64(lt.ascent), lt.descent()
	mid := float64(rect.Min.Y+rect.Max.Y) / 2
	if trimmed {
		mid += math.Ceil(float64(lip) / 2)
	}
	lt.draw(dst, W/2-(right-left)/2-left, mid-(asc+desc)/2-desc+math.Floor(asc*.22), text, ink)
	return nil
}

// paintEdgeBar draws the score as a strip across the poster: a dark track
// with a light lip, the fill and, from the threshold up, a glow behind both.
func paintEdgeBar(dst *image.RGBA, v *InfoLine, score int) {
	b := dst.Bounds()
	W := float64(b.Dx())
	k := W / 500
	score = min(100, max(0, score))
	h := max(6, int(math.Round(14*k)))
	y1 := b.Max.Y - int(math.Round(v.Bar.Bottom*float64(b.Dy())))
	y0 := y1 - h
	fill := int(math.Round(W * float64(score) / 100))
	if fill == 0 {
		return
	}
	left, right := scoreBandEnds(v.Palette, score)
	white := rgbf{1, 1, 1}
	from, to := toRGBF(left).mix(white, .1), toRGBF(right).mix(white, .1)
	if g := v.Bar.Glow; g != nil && score >= g.Threshold && g.Alpha > 0 && g.Blur > 0 {
		c := white
		switch {
		case g.Color == "match":
			c = from.mix(to, .5)
		case validHex(g.Color):
			c = toRGBF(parseHexAccent(g.Color))
		}
		grow := int(math.Round(9.5 * g.Blur * k))
		sigma := 5.5 * g.Blur * k
		pad := int(math.Ceil(sigma * 3))
		area := image.Rect(b.Min.X, y0-grow-pad, b.Min.X+fill+grow+pad, y1)
		w, rows := area.Dx(), area.Dy()
		mask := make([]float64, w*rows)
		for y := range rows {
			for x := range w {
				if area.Min.Y+y >= y0-grow && x < fill+grow {
					mask[y*w+x] = 1
				}
			}
		}
		mask = blurPlane(mask, w, rows, sigma)
		for y := range rows {
			for x := range w {
				if p := image.Pt(area.Min.X+x, area.Min.Y+y); p.In(b) {
					layPixel(dst, dst.PixOffset(p.X, p.Y), c, mask[y*w+x]*float64(g.Alpha)/255)
				}
			}
		}
	}
	lip := max(1, int(math.Round(3*k)))
	radius := float64(h) / 2
	for y := max(y0, b.Min.Y); y < min(y1, b.Max.Y); y++ {
		for x := range b.Dx() {
			i := dst.PixOffset(b.Min.X+x, y)
			if y < y0+lip {
				layPixel(dst, i, white, .12)
			} else {
				layPixel(dst, i, rgbf{}, .45)
			}
			if x < fill {
				a := 1.0
				if score < 100 {
					a = boxCoverage(x, y, -2*radius, float64(y0), float64(fill), float64(y1), radius)
				}
				layPixel(dst, i, from.mix(to, float64(x)/float64(max(1, fill-1))), a)
			}
		}
	}
}
