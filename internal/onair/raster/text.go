package raster

import (
	"image"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/onair/fonts"
	"github.com/braedonsaunders/ether/internal/onair/scene"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

func (r *render) text(limit image.Rectangle, l scene.Layer, m, inv matrix) *image.RGBA {
	id := r.s(l.Font)
	parsed := r.parsed[id]
	if parsed == nil {
		parsed = r.b.Fonts[id]
		if parsed == nil {
			parsed, _ = fonts.Parse(id)
		}
		r.parsed[id] = parsed
	}
	if parsed == nil {
		return nil
	}
	// Fall back for missing Greek/Cyrillic/Latin glyphs. A future caller can
	// extend fonts.Bytes with the separately managed CJK font store.
	var sfntBuffer sfnt.Buffer
	text := r.s(l.Text)
	for _, ch := range text {
		index, _ := parsed.GlyphIndex(&sfntBuffer, ch)
		if index == 0 {
			fallback := r.parsed["notosans"]
			if fallback == nil {
				fallback, _ = fonts.Parse("notosans")
				r.parsed["notosans"] = fallback
			}
			if fallback != nil {
				parsed = fallback
			}
			break
		}
	}
	size := r.n(l.Size, 60)
	track := r.n(l.Track, 0)
	for _, b := range l.Behave {
		if p := b.Typewriter; p != nil {
			n := int(max(0, math.Floor((r.t-p.Start)/max(.001, p.Step))+1))
			rs := []rune(text)
			text = string(rs[:min(len(rs), n)])
		}
	}
	// Render locally at target density, then transform the glyph mask. Faces belong to this call.
	density := math.Hypot(m.a, m.b)
	if density < .001 {
		return nil
	}
	face, e := opentype.NewFace(parsed, &opentype.FaceOptions{Size: size * density, DPI: 72, Hinting: font.HintingNone})
	if e != nil {
		return nil
	}
	defer func() { face.Close() }()
	measure := func(s string) float64 {
		return float64(font.MeasureString(face, s))/64/density + float64(max(0, utf8.RuneCountInString(s)-1))*track
	}
	var shrinkWidth float64
	if l.Fit == "shrink" && l.MaxWidth > 0 {
		shrinkWidth = measure(text)
	}
	if shrinkWidth > 0 && shrinkWidth > l.MaxWidth {
		ratio := l.MaxWidth / shrinkWidth
		size *= ratio
		track *= ratio
		face.Close()
		face, _ = opentype.NewFace(parsed, &opentype.FaceOptions{Size: size * density, DPI: 72})
		if face == nil {
			return nil
		}
	}
	lines := []string{text}
	if l.Fit == "wrap" && l.MaxWidth > 0 {
		lines = nil
		line := ""
		for _, word := range strings.Fields(text) {
			test := word
			if line != "" {
				test = line + " " + word
			}
			if line != "" && measure(test) > l.MaxWidth {
				lines = append(lines, line)
				line = word
			} else {
				line = test
			}
		}
		lines = append(lines, line)
	}
	if l.MaxLines > 0 && len(lines) > l.MaxLines {
		lines = lines[:l.MaxLines]
		last := []rune(lines[len(lines)-1])
		for len(last) > 0 && measure(string(last)+"…") > l.MaxWidth {
			last = last[:len(last)-1]
		}
		lines[len(lines)-1] = string(last) + "…"
	}
	maxW := 0.0
	widths := make([]float64, len(lines))
	for i, line := range lines {
		widths[i] = measure(line)
		maxW = max(maxW, widths[i])
	}
	if l.MaxWidth > 0 {
		maxW = min(maxW, l.MaxWidth)
	}
	if maxW <= 0 {
		return nil
	}
	mask := r.scratch.alpha(image.Rect(0, 0, int(math.Ceil((maxW+size)*density)), int(math.Ceil((size*1.25*float64(len(lines))+size)*density))))
	defer r.scratch.release(mask.Pix)
	for j, line := range lines {
		width := widths[j]
		x := size / 2
		if l.Align == "center" {
			x += (maxW - width) / 2
		} else if l.Align == "right" {
			x += maxW - width
		}
		d := font.Drawer{Dst: mask, Src: image.White, Face: face, Dot: fixed.Point26_6{X: fixed.Int26_6(x * density * 64), Y: fixed.Int26_6((size + float64(j)*size*1.15) * density * 64)}}
		if track == 0 {
			d.DrawString(line)
			continue
		}
		prev := rune(-1)
		for _, ch := range line {
			if prev >= 0 {
				d.Dot.X += face.Kern(prev, ch) + fixed.Int26_6(track*density*64)
			}
			d.DrawString(string(ch))
			prev = ch
		}
	}
	if l.Weight >= 600 {
		radius := max(1, int(math.Round(size*density*.012)))
		original := r.scratch.take(len(mask.Pix))
		copy(original, mask.Pix)
		for y := 0; y < mask.Rect.Dy(); y++ {
			for x := 0; x < mask.Rect.Dx(); x++ {
				a := original[y*mask.Stride+x]
				for dx := 1; dx <= radius && x >= dx; dx++ {
					a = max(a, original[y*mask.Stride+x-dx])
				}
				mask.Pix[y*mask.Stride+x] = a
			}
		}
		r.scratch.release(original)
	}
	ox := -size / 2
	if l.Align == "center" {
		ox -= maxW / 2
	} else if l.Align == "right" {
		ox -= maxW
	}
	x0, x1 := ox, ox+float64(mask.Rect.Dx())/density
	if l.MaxWidth > 0 && l.Align != "center" && l.Align != "right" {
		x0, x1 = max(x0, 0), min(x1, l.MaxWidth)
	}
	bounds := transformedBounds(m, inv, x0, -size, x1, float64(mask.Rect.Dy())/density-size, limit)
	if bounds.Empty() {
		return nil
	}
	out := r.scratch.alpha(bounds)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			p := inv.point(point{float64(x) + .5, float64(y) + .5})
			if l.MaxWidth > 0 && l.Align != "center" && l.Align != "right" && (p.x < 0 || p.x >= l.MaxWidth) {
				continue
			}
			xx, yy := (p.x-ox)*density, (p.y+size)*density
			if xx >= 0 && yy >= 0 && xx < float64(mask.Rect.Dx()) && yy < float64(mask.Rect.Dy()) {
				out.Pix[out.PixOffset(x, y)] = mask.Pix[int(yy)*mask.Stride+int(xx)]
			}
		}
	}
	dst := r.scratch.rgba(bounds)
	r.paint(dst, out, bounds, l.Fill, inv)
	r.scratch.release(out.Pix)
	return dst
}
