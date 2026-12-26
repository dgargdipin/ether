// Package posterink implements reusable artwork overlay primitives.
package posterink

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"strconv"
	"strings"

	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

type SegmentKind uint8

const (
	Text SegmentKind = iota
	Dot
	Bullet
	Pip
	Star
)

type Segment struct {
	Kind  SegmentKind
	Text  string
	Field Field
}

type Field uint8

const (
	Genre Field = iota
	Year
	Score
)

type Fields struct {
	Genre string
	Year  int
	Score string
}

type FieldPart struct {
	Field  Field
	Before []SegmentKind
}

// InfoSegments assembles only the requested, populated fields. The caller
// supplies separator order for its composition. Marks attached to the score
// can remain when the score is the first visible field.
func InfoSegments(fields Fields, order []FieldPart, leadingScoreMark bool) []Segment {
	out := make([]Segment, 0, len(order)*2)
	for _, part := range order {
		var value string
		switch part.Field {
		case Genre:
			value = strings.TrimSpace(fields.Genre)
		case Year:
			if fields.Year > 0 {
				value = strconv.Itoa(fields.Year)
			}
		case Score:
			value = strings.TrimSpace(fields.Score)
		}
		if value == "" {
			continue
		}
		hasPrevious := len(out) > 0
		for _, mark := range part.Before {
			if hasPrevious || (part.Field == Score && leadingScoreMark && mark == Star) {
				out = append(out, Segment{Kind: mark})
			}
		}
		out = append(out, Segment{Kind: Text, Text: value, Field: part.Field})
	}
	return out
}

// PlaceMeasuredLine returns whole-pixel pen positions for text with
// separately measured spaces before it. The first space is normally zero.
func PlaceMeasuredLine(widths, spaces []int, right int, center float64, centered bool) []int {
	width := 0
	for i, advance := range widths {
		width += spaces[i] + advance
	}
	left := right - width
	if centered {
		left += nearestEven(center - (float64(left)+float64(right))/2)
	}
	positions := make([]int, len(widths))
	for i, advance := range widths {
		positions[i] = left + spaces[i]
		left = positions[i] + advance
	}
	return positions
}

func nearestEven(v float64) int { return int(math.RoundToEven(v)) }

// FitMeasuredLabel finds a font size that fits when text is drawn with
// inexact pixel advances. A bisection bounds both work and fitting error.
func FitMeasuredLabel(size, limit float64, measure func(float64) (float64, error)) (float64, error) {
	width, err := measure(size)
	if err != nil || width <= limit {
		return size, err
	}
	lo, hi := min(1, size), size
	for hi-lo > .125 {
		mid := (lo + hi) / 2
		width, err = measure(mid)
		if err != nil {
			return 0, err
		}
		if width <= limit {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo, nil
}

type Alignment uint8

const (
	Left Alignment = iota
	Center
	Right
)

type LineStyle struct {
	Face                                                    font.Face
	Ink, MarkInk                                            color.NRGBA
	Align                                                   Alignment
	Gap, DotSize, BulletSize, PipWidth, PipHeight, StarSize float64
	Weight                                                  float64
	Tracking                                                float64
	// MarkGap, when positive, is the gap between adjacent ornament marks.
	MarkGap        float64
	VerticalOffset int
}

// LabelWidth measures the mask that the label painter will actually fit.
func LabelWidth(style LineStyle, text string) int {
	if style.Face == nil {
		return 0
	}
	return labelBounds(style, text).Dx()
}

func labelBounds(style LineStyle, text string) image.Rectangle {
	b, _ := font.BoundString(style.Face, text)
	if b.Max.X <= b.Min.X || b.Max.Y <= b.Min.Y {
		return image.Rectangle{}
	}
	gaps := max(0, len([]rune(text))-1)
	tracking := fixed.Int26_6(nearest(style.Tracking*64)) * fixed.Int26_6(gaps)
	return image.Rect(b.Min.X.Floor(), b.Min.Y.Floor(),
		(b.Max.X+tracking).Ceil()+int(math.Ceil(style.Weight)), b.Max.Y.Ceil())
}

func textMask(style LineStyle, text string) *image.Alpha {
	b := labelBounds(style, text)
	mask := image.NewAlpha(image.Rect(0, 0, b.Dx(), b.Dy()))
	if b.Empty() {
		return mask
	}
	px := int(math.Ceil(style.Weight))
	d := font.Drawer{Dst: mask, Src: image.White, Face: style.Face}
	for i := 0; i <= px; i++ {
		ink := uint8(255)
		if i > 0 {
			ink = uint8(math.Round(255 * min(1, max(0, style.Weight-float64(i-1)))))
		}
		d.Src = image.NewUniform(color.Alpha{A: ink})
		d.Dot = fixed.P(i-b.Min.X, -b.Min.Y)
		if style.Tracking == 0 {
			d.DrawString(text)
			continue
		}
		var prev rune
		for n, char := range text {
			if n > 0 {
				d.Dot.X += style.Face.Kern(prev, char) + fixed.Int26_6(nearest(style.Tracking*64))
			}
			d.DrawString(string(char))
			prev = char
		}
	}
	return mask
}

func alignX(box image.Rectangle, width int, a Alignment) int {
	switch a {
	case Left:
		return box.Min.X
	case Right:
		return box.Max.X - width
	default:
		return box.Min.X + (box.Dx()-width)/2
	}
}

func alphaAt(mask *image.Alpha, x, y int) uint8 { return mask.AlphaAt(x, y).A }

// PaintInfoLabel scales a baseline-independent ink mask uniformly if the
// label exceeds its allotted box, then aligns it inside that box.
func PaintInfoLabel(dst draw.Image, box image.Rectangle, label string, style LineStyle) {
	if box.Empty() || style.Face == nil || strings.TrimSpace(label) == "" {
		return
	}
	mask := textMask(style, label)
	paintFittedMask(dst, box, mask, style)
}

func paintFittedMask(dst draw.Image, box image.Rectangle, mask *image.Alpha, style LineStyle) {
	w, h := mask.Rect.Dx(), mask.Rect.Dy()
	if w == 0 || h == 0 || box.Empty() {
		return
	}
	scale := min(1, float64(box.Dx())/float64(w), float64(box.Dy())/float64(h))
	tw, th := max(1, nearest(scale*float64(w))), max(1, nearest(scale*float64(h)))
	x, y := alignX(box, tw, style.Align), box.Min.Y+(box.Dy()-th)/2+style.VerticalOffset
	if scale == 1 {
		r := image.Rect(x, y, x+w, y+h).Intersect(box)
		draw.DrawMask(dst, r, image.NewUniform(style.Ink), image.Point{}, mask, r.Min.Sub(image.Pt(x, y)), draw.Over)
		return
	}
	for py := y; py < y+th; py++ {
		for px := x; px < x+tw; px++ {
			p := image.Pt(px, py)
			if !p.In(box) {
				continue
			}
			sx, sy := (float64(px-x)+.5)*float64(w)/float64(tw)-.5, (float64(py-y)+.5)*float64(h)/float64(th)-.5
			x0, y0 := int(math.Floor(sx)), int(math.Floor(sy))
			fx, fy := sx-float64(x0), sy-float64(y0)
			top := float64(alphaAt(mask, x0, y0))*(1-fx) + float64(alphaAt(mask, x0+1, y0))*fx
			bottom := float64(alphaAt(mask, x0, y0+1))*(1-fx) + float64(alphaAt(mask, x0+1, y0+1))*fx
			blend(dst, px, py, style.Ink, (top*(1-fy)+bottom*fy)/255)
		}
	}
}

type lineItem struct {
	mask          *image.Alpha
	kind          SegmentKind
	width, height int
	x             int
}

func lineItems(segments []Segment, style LineStyle) ([]lineItem, int, int) {
	var items []lineItem
	width, height := 0, 0
	for _, segment := range segments {
		part := lineItem{kind: segment.Kind}
		switch segment.Kind {
		case Text:
			part.mask = textMask(style, segment.Text)
			part.width, part.height = part.mask.Rect.Dx(), part.mask.Rect.Dy()
		case Dot:
			part.width, part.height = nearest(style.DotSize), nearest(style.DotSize)
		case Bullet:
			part.width, part.height = nearest(style.BulletSize), nearest(style.BulletSize)
		case Pip:
			part.width, part.height = nearest(style.PipWidth), nearest(style.PipHeight)
		case Star:
			part.width, part.height = nearest(style.StarSize), nearest(style.StarSize)
		}
		if part.width <= 0 || part.height <= 0 {
			continue
		}
		if len(items) > 0 {
			gap := style.Gap
			if part.kind != Text && items[len(items)-1].kind != Text && style.MarkGap > 0 {
				gap = style.MarkGap
			}
			width += nearest(gap)
		}
		part.x = width
		width += part.width
		height = max(height, part.height)
		items = append(items, part)
	}
	return items, width, height
}

// PaintInfoLine measures the complete line before aligning it. Text and
// ornament widths both participate in fitting and horizontal alignment.
func PaintInfoLine(dst draw.Image, box image.Rectangle, segments []Segment, style LineStyle) {
	if style.Face == nil || box.Empty() {
		return
	}
	dst = clipDraw(dst, box)
	items, w, h := lineItems(segments, style)
	if w == 0 || h == 0 {
		return
	}
	if w > box.Dx() || h > box.Dy() {
		tmp := image.NewRGBA(image.Rect(0, 0, w, h))
		fitStyle := style
		fitStyle.VerticalOffset = 0
		paintLineItems(tmp, tmp.Bounds(), items, w, fitStyle)
		paintFittedImage(dst, box, tmp, style.Align, style.VerticalOffset)
		return
	}
	paintLineItems(dst, box, items, w, style)
}

func paintLineItems(dst draw.Image, box image.Rectangle, items []lineItem, w int, style LineStyle) {
	left := alignX(box, w, style.Align)
	for _, part := range items {
		x, y := left+part.x, box.Min.Y+(box.Dy()-part.height)/2+style.VerticalOffset
		r := image.Rect(x, y, x+part.width, y+part.height)
		if part.mask != nil {
			draw.DrawMask(dst, r, image.NewUniform(style.Ink), image.Point{}, part.mask, image.Point{}, draw.Over)
			continue
		}
		if part.kind == Star {
			paintStar(dst, r, style.MarkInk)
		} else {
			RoundRect(dst, r, float64(part.width)/2, style.MarkInk)
		}
	}
}
