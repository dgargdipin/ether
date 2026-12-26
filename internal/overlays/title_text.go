package overlays

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"
	"sync"
	"unicode"

	"github.com/braedonsaunders/ether/internal/onair/fonts"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// TitleTextStyle supplies lettering when the artwork is textless and no title
// logo is available. Size, bottom clearance and shadow offset use the poster
// height. LineHeight is the baseline advance relative to the type size.
type TitleTextStyle struct {
	Font       string  `json:"font"`
	Uppercase  bool    `json:"uppercase"`
	MaxLines   int     `json:"maxLines"`
	Size       float64 `json:"size"`
	LineHeight float64 `json:"lineHeight"`
	Bottom     float64 `json:"bottom"`
	Shadow     float64 `json:"shadow"`
}

func defaultTitleTextStyle() TitleTextStyle {
	return TitleTextStyle{
		Font: "bebasneue", Uppercase: true, MaxLines: 2, Size: .1427,
		LineHeight: .832, Bottom: .286, Shadow: .0053,
	}
}

func (v *TitleTextStyle) normalize() {
	defaults := defaultTitleTextStyle()
	v.Font = strings.ToLower(strings.TrimSpace(v.Font))
	if v.Font == "" {
		v.Font = defaults.Font
	}
	if v.MaxLines == 0 {
		v.MaxLines = defaults.MaxLines
	}
	if v.Size == 0 {
		v.Size = defaults.Size
	}
	if v.LineHeight == 0 {
		v.LineHeight = defaults.LineHeight
	}
}

func (v TitleTextStyle) valid() bool {
	return (v.Font == "anton" || v.Font == "bebasneue" || labelFontKnown(v.Font)) &&
		v.MaxLines >= 1 && v.MaxLines <= 4 && inRange(v.Size, .02, .2) &&
		inRange(v.LineHeight, .7, 1.5) && inRange(v.Bottom, 0, .85) && inRange(v.Shadow, 0, .03)
}

var antonTitleFont = sync.OnceValues(func() (*opentype.Font, error) { return opentype.Parse(rankDisplayFont) })
var bebasTitleFont = sync.OnceValues(func() (*opentype.Font, error) {
	return readTitleFont("labelfonts/bebasneue-regular.ttf")
})
var unicodeTitleFont = sync.OnceValues(func() (*opentype.Font, error) { return fonts.Parse("notosans") })
var japaneseTitleFont = sync.OnceValues(func() (*opentype.Font, error) {
	return readTitleFont("labelfonts/notojapanese.ttf")
})

func readTitleFont(path string) (*opentype.Font, error) {
	data, err := labelFontFS.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return opentype.Parse(data)
}

func supportsTitle(face font.Face, title string) bool {
	for _, r := range title {
		if _, ok := face.GlyphAdvance(r); !ok && !unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func titleFont(key, title string) (*opentype.Font, error) {
	var primary *opentype.Font
	var err error
	switch key {
	case "bebasneue":
		primary, err = bebasTitleFont()
	case "anton":
		primary, err = antonTitleFont()
	default:
		primary, err = parsedLabelFont(key)
	}
	if err != nil {
		return nil, err
	}
	for _, load := range []func() (*opentype.Font, error){func() (*opentype.Font, error) { return primary, nil }, unicodeTitleFont, japaneseTitleFont} {
		parsed, err := load()
		if err != nil {
			return nil, err
		}
		face, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: 16, DPI: 72})
		if err != nil {
			return nil, err
		}
		ok := supportsTitle(face, title)
		face.Close()
		if ok {
			return parsed, nil
		}
	}
	// Use the selected style for titles containing an unsupported glyph.
	return primary, nil
}

func titleWords(title string) ([]string, string) {
	if !strings.ContainsRune(title, ' ') && strings.ContainsFunc(title, func(r rune) bool {
		return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
	}) {
		var words []string
		for _, r := range title {
			if len(words) > 0 && unicode.IsMark(r) {
				words[len(words)-1] += string(r)
			} else {
				words = append(words, string(r))
			}
		}
		return words, ""
	}
	return strings.Fields(title), " "
}

func wrapTitle(words []string, join string, face font.Face, width int) []string {
	var lines []string
	var line string
	for _, word := range words {
		next := word
		if line != "" {
			next = line + join + word
		}
		if line != "" && font.MeasureString(face, next).Ceil() > width {
			lines = append(lines, line)
			line = word
		} else {
			line = next
		}
	}
	return append(lines, line)
}

func renderTitleText(title string, style TitleTextStyle, bounds image.Rectangle) (*image.RGBA, error) {
	if style.Uppercase {
		title = strings.ToUpper(title)
	}
	title = strings.Join(strings.Fields(title), " ")
	words, join := titleWords(title)
	parsed, err := titleFont(style.Font, title)
	if err != nil {
		return nil, err
	}
	width := max(1, bounds.Dx()*3/4)
	height := float64(bounds.Dy())
	bottom := bounds.Max.Y - int(math.Round(height*style.Bottom))
	maxSize := max(1, height*style.Size)
	size := maxSize
	addedFitMargin := false
	for {
		face, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: size, DPI: 72})
		if err != nil {
			return nil, err
		}
		lines := wrapTitle(words, join, face, width)
		step := int(math.Round(size * style.LineHeight))
		last, _ := font.BoundString(face, lines[len(lines)-1])
		first, _ := font.BoundString(face, lines[0])
		baseline := bottom - last.Max.Y.Ceil()
		if size < maxSize {
			// A long title shrinks around the original title area's centre.
			// Its last line should not stay pinned to the bottom of that area.
			capHeight := float64(face.Metrics().CapHeight.Ceil()) * maxSize / size
			nominalHeight := capHeight + maxSize*float64(style.MaxLines-1)*style.LineHeight
			actualHeight := float64((len(lines)-1)*step + last.Max.Y.Ceil() - first.Min.Y.Floor())
			baseline -= max(0, int(math.Round((nominalHeight-actualHeight)/2)))
		}
		fits := len(lines) <= style.MaxLines && baseline-(len(lines)-1)*step+first.Min.Y.Floor() >= bounds.Min.Y
		for _, line := range lines {
			box, _ := font.BoundString(face, line)
			fits = fits && (box.Max.X-box.Min.X).Ceil() <= width
		}
		if fits && size < maxSize && !addedFitMargin && len(lines) > 1 {
			addedFitMargin = true
			face.Close()
			size = max(1, size*.98)
			continue
		} else if fits || size <= 1 {
			shadow := int(math.Round(height * style.Shadow * size / maxSize))
			out := paintTitleLines(bounds, face, lines, baseline, step, shadow, style.Font == "anton", size)
			face.Close()
			return out, nil
		}
		face.Close()
		size = max(1, size*.94)
	}
}

func paintTitleLines(bounds image.Rectangle, face font.Face, lines []string, baseline, step, shadow int, softenAnton bool, size float64) *image.RGBA {
	mask := image.NewAlpha(bounds)
	ink := font.Drawer{Dst: mask, Face: face, Src: image.Opaque}
	var area image.Rectangle
	for i, line := range lines {
		box, _ := font.BoundString(face, line)
		x := fixed.I(bounds.Min.X+bounds.Dx()/2) - (box.Min.X+box.Max.X)/2
		y := fixed.I(baseline - (len(lines)-1-i)*step)
		ink.Dot = fixed.Point26_6{X: x, Y: y}
		ink.DrawString(line)
		rect := image.Rect((x + box.Min.X).Floor(), (y + box.Min.Y).Floor(), (x+box.Max.X).Ceil()+1, (y+box.Max.Y).Ceil()+1)
		area = area.Union(rect)
	}
	area = area.Intersect(bounds)
	if softenAnton {
		// Lighten Anton's heavy strokes by a fraction of a pixel at the
		// output size. Other faces retain their own weight and outlines.
		lighter := image.NewAlpha(area)
		fraction := min(.8, size/110)
		for y := area.Min.Y; y < area.Max.Y; y++ {
			for x := area.Min.X; x < area.Max.X; x++ {
				a := mask.AlphaAt(x, y).A
				near := min(a, mask.AlphaAt(x-1, y).A, mask.AlphaAt(x+1, y).A,
					mask.AlphaAt(x, y-1).A, mask.AlphaAt(x, y+1).A)
				lighter.SetAlpha(x, y, color.Alpha{A: a - uint8(math.Round(fraction*float64(a-near)))})
			}
		}
		mask = lighter
	}
	out := image.NewRGBA(bounds)
	if shadow > 0 {
		draw.DrawMask(out, area.Add(image.Pt(shadow, shadow)), image.NewUniform(color.NRGBA{A: 230}),
			image.Point{}, mask, area.Min, draw.Over)
	}
	draw.DrawMask(out, area, image.White, image.Point{}, mask, area.Min, draw.Over)
	return out
}
