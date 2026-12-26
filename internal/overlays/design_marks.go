package overlays

import (
	"errors"
	"image"
	"image/color"
	"math"
	"slices"
	"strings"

	"golang.org/x/image/vector"
)

// MarksLayer draws the quality marks at an exact place, instead of the
// quality layer's automatic look.
type MarksLayer struct {
	// Style "tier" is a slim bar in bronze, silver or gold by how many of
	// 4K, Dolby Vision and Remux the release has; "tiles" is a row of small
	// grey tiles, one per mark.
	Style string `json:"style"`
	// Side is the poster side X is measured from.
	Side string `json:"side"`
	// X is the gap to the side, as a fraction of the width; Y the top, as a
	// fraction of the height.
	X float64 `json:"x"`
	Y float64 `json:"y"`
	// Size is the marks' height and Gap the space between tiles, both as
	// fractions of the width.
	Size float64 `json:"size"`
	Gap  float64 `json:"gap"`
}

func normalizeMarksLayer(v *MarksLayer) {
	v.Style, v.Side = strings.ToLower(strings.TrimSpace(v.Style)), strings.ToLower(strings.TrimSpace(v.Side))
	if v.Style == "" {
		v.Style = "tier"
	}
	if v.Side == "" {
		v.Side = "left"
	}
	if v.Size == 0 {
		v.Size = .04
	}
}

func validateMarksLayer(v *MarksLayer) error {
	if (v.Style != "tier" && v.Style != "tiles") || (v.Side != "left" && v.Side != "right") ||
		!inRange(v.X, 0, 1) || !inRange(v.Y, 0, 1) || !inRange(v.Size, .002, .4) || !inRange(v.Gap, 0, .2) {
		return errors.New("quality marks are out of range")
	}
	return nil
}

// tierInk is a tier bar's lit and shaded halves.
var tierInk = [4][2]color.NRGBA{
	{{141, 141, 149, 103}, {132, 132, 139, 75}}, // quality not known yet
	{{219, 144, 86, 163}, {202, 111, 46, 126}},
	{{236, 239, 248, 163}, {218, 224, 240, 126}},
	{{254, 220, 108, 218}, {254, 205, 59, 201}},
}

// paintMarks draws the marks for a release's quality tokens.
func (s *Service) paintMarks(dst *image.RGBA, l *DesignLayers, tokens []string) error {
	v := l.Marks
	b := dst.Bounds()
	W, H := float64(b.Dx()), float64(b.Dy())
	k := W / 500
	h := int(math.Round(v.Size * W))
	top := b.Min.Y + int(math.Floor(v.Y*H))
	has := func(names ...string) bool {
		return slices.ContainsFunc(tokens, func(t string) bool { return slices.Contains(names, strings.ToUpper(strings.TrimSpace(t))) })
	}
	uhd, vision, remux := has("4K", "UHD", "2160P"), has("DV", "DOLBY VISION"), has("REMUX")
	if v.Style == "tier" {
		tier := 0
		for _, ok := range []bool{uhd, vision, remux} {
			if ok {
				tier++
			}
		}
		if tier == 0 && len(tokens) > 0 {
			return nil
		}
		half := max(1, int(math.Round(2*k)))
		x := b.Min.X + int(math.Round(v.X*W))
		if v.Side == "right" {
			x = b.Max.X - int(math.Round(v.X*W)) - 2*half
		}
		rect := image.Rect(x, top, x+2*half, top+h)
		cover := func(px, py int, _ float64) float64 {
			return boxCoverage(px, py, float64(rect.Min.X), float64(rect.Min.Y), float64(rect.Max.X), float64(rect.Max.Y), k)
		}
		paintSoftShadow(dst, rect, cover, 6*k, 0, .25)
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			for px := rect.Min.X; px < rect.Max.X; px++ {
				if !image.Pt(px, y).In(b) {
					continue
				}
				ink := tierInk[tier][0]
				if px-rect.Min.X >= half {
					ink = tierInk[tier][1]
				}
				layPixel(dst, dst.PixOffset(px, y), toRGBF(ink), cover(px, y, 0)*float64(ink.A)/255)
			}
		}
		return nil
	}

	var tiles []string
	if uhd {
		tiles = append(tiles, "4K")
	}
	if vision {
		tiles = append(tiles, "DV")
	}
	if remux {
		tiles = append(tiles, "REMUX")
	}
	if len(tiles) == 0 {
		return nil
	}
	tw, gap := int(math.Round(float64(h)*1.43)), int(math.Round(v.Gap*W))
	x := b.Min.X + int(math.Round(v.X*W))
	if v.Side == "right" {
		x = b.Max.X - int(math.Round(v.X*W)) - len(tiles)*tw - (len(tiles)-1)*gap
	}
	for _, tile := range tiles {
		rect := image.Rect(x, top, x+tw, top+h)
		x += tw + gap
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			for px := rect.Min.X; px < rect.Max.X; px++ {
				if !image.Pt(px, y).In(b) {
					continue
				}
				g := 192. / 255
				if px == rect.Min.X || px == rect.Max.X-1 || y == rect.Min.Y || y == rect.Max.Y-1 {
					g = 198. / 255
				}
				layPixel(dst, dst.PixOffset(px, y), rgbf{g, g, g}, 1)
			}
		}
		if tile == "DV" {
			paintDolbyMark(dst, rect)
			continue
		}
		// Lettering fills most of its tile: 4K wide and heavy, a word
		// smaller.
		fillW, fillH := .7, .6
		if tile == "REMUX" {
			fillW, fillH = .82, .34
		}
		if err := s.paintTileLetters(dst, rect, tile, fillW, fillH); err != nil {
			return err
		}
	}
	return nil
}

// paintTileLetters sets text in Ether's label font, stretched to fill
// fillW by fillH of the tile and thickened to stay solid when small.
func (s *Service) paintTileLetters(dst *image.RGBA, rect image.Rectangle, text string, fillW, fillH float64) error {
	r := rect.Intersect(dst.Bounds())
	if r.Empty() {
		return nil
	}
	const size = 100
	lt, err := s.labelText(&DesignLayers{Font: "inter"}, size)
	if err != nil {
		return err
	}
	// Measure the ink once, then draw it into the box.
	x0, y0, x1, y1 := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	lt.outline(vector.NewRasterizer(1, 1), text, 0, 0, func(u, v float64) (float32, float32) {
		x0, y0, x1, y1 = min(x0, u), min(y0, v), max(x1, u), max(y1, v)
		return 0, 0
	})
	if x1 <= x0 || y1 <= y0 {
		return nil
	}
	W, H := float64(rect.Dx()), float64(rect.Dy())
	weight := H * .022
	bw, bh := W*fillW-2*weight, H*fillH
	ox, oy := float64(rect.Min.X-r.Min.X)+(W-bw)/2, float64(rect.Min.Y-r.Min.Y)+(H-bh)/2
	z := vector.NewRasterizer(r.Dx(), r.Dy())
	for _, d := range []float64{-weight, 0, weight} {
		lt.outline(z, text, 0, 0, func(u, v float64) (float32, float32) {
			return float32(ox + d + (u-x0)/(x1-x0)*bw), float32(oy + (v-y0)/(y1-y0)*bh)
		})
	}
	z.Draw(dst, r, image.NewUniform(color.NRGBA{A: 255}), image.Point{})
	return nil
}

// paintDolbyMark centres the double-D symbol on a tile. The outline is that
// of "Dolby logo 2019.svg" on Wikimedia Commons (public domain; the mark is
// Dolby's trademark), 279.08 by 193.28 units.
func paintDolbyMark(dst *image.RGBA, rect image.Rectangle) {
	r := rect.Intersect(dst.Bounds())
	if r.Empty() {
		return
	}
	const w, h = 279.0836, 193.2763
	k := float64(rect.Dy()) * .74 / h
	ox := float64(rect.Min.X-r.Min.X) + (float64(rect.Dx())-w*k)/2
	oy := float64(rect.Min.Y-r.Min.Y) + (float64(rect.Dy())-h*k)/2
	z := vector.NewRasterizer(r.Dx(), r.Dy())
	for _, flip := range []bool{false, true} {
		at := func(x, y float64) (float32, float32) {
			if flip {
				x = w - x
			}
			return float32(ox + x*k), float32(oy + y*k)
		}
		cube := func(a, b, c, d, e, f float64) {
			ax, ay := at(a, b)
			bx, by := at(c, d)
			cx, cy := at(e, f)
			z.CubeTo(ax, ay, bx, by, cx, cy)
		}
		z.MoveTo(at(0, 0))
		z.LineTo(at(28.1352, 0))
		cube(81.9589, 0, 124.7733, 44.0376, 124.7733, 96.6381)
		cube(124.7733, 149.2386, 80.7357, h, 28.1352, h)
		z.LineTo(at(0, h))
		z.ClosePath()
	}
	z.Draw(dst, r, image.NewUniform(color.NRGBA{A: 255}), image.Point{})
}
