package overlays

import (
	"bytes"
	"context"
	"embed"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"slices"

	"github.com/braedonsaunders/ether/internal/artwork"
	"golang.org/x/image/font"
)

// Lucide icons as used by the console. See credits_icons/LICENSE.
//
//go:embed credits_icons/*.svg
var creditsIcons embed.FS

type creditsGlyphKey struct {
	icon   string
	height int
}

var creditsGlyphs = newPosterRasterCache[creditsGlyphKey](8<<20, func(glyph *image.Alpha) int64 {
	return int64(len(glyph.Pix))
})

func loadCreditsGlyph(ctx context.Context, icon string, height int) image.Image {
	switch icon {
	case "":
		icon = "film"
	case "film", "star", "clapper", "popcorn", "sparkles", "ticket":
	default:
		return nil
	}
	if height > artwork.MaxRasterDimension {
		return nil
	}

	key := creditsGlyphKey{icon, height}
	creditsGlyphs.mu.Lock()
	defer creditsGlyphs.mu.Unlock()
	if glyph, ok := creditsGlyphs.items.Get(key); ok {
		return glyph
	}
	svg, err := creditsIcons.ReadFile("credits_icons/" + icon + ".svg")
	if err != nil {
		return nil
	}
	data, _, err := ratingIconRasterizer.Rasterize(ctx, "", svg, artwork.RasterOptions{Height: height, Format: "png"})
	if err != nil {
		return nil
	}
	decoded, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	// The glyph is only used as a mask. Keep just the decoded alpha channel.
	glyph := image.NewAlpha(decoded.Bounds())
	draw.Draw(glyph, glyph.Bounds(), decoded, decoded.Bounds().Min, draw.Src)
	creditsGlyphs.items.Add(key, glyph)
	return glyph
}

func creditsSafeArea(bounds image.Rectangle, cfg Settings, elements PosterElements, sc func(float64) int, scale float64) image.Rectangle {
	p := cfg.Canvas.objectPlacement("status-frame")
	if elements.Frame == nil || !cfg.StatusFrame.active() || p.Hidden || (p.Opacity != nil && *p.Opacity <= 0) {
		return image.Rectangle{}
	}
	frame := cfg.StatusFrame.layout(bounds, sc, scale)
	safe := bounds.Inset(max(frame.radius, frame.inset+sc(8)))
	if !frame.band.Empty() {
		if cfg.StatusFrame.Banner == "bottom" {
			safe.Max.Y = min(safe.Max.Y, frame.band.Min.Y-sc(8))
		} else {
			safe.Min.Y = max(safe.Min.Y, frame.band.Max.Y+sc(8))
		}
	}
	return safe
}

func (s *Service) paintCreditsBadge(ctx context.Context, dst *image.RGBA, label, fallback string, cfg Settings, top topZonePlan, safe image.Rectangle, tint, accent color.NRGBA, sc func(float64) int, scale float64) error {
	face, label, err := s.ribbonFace(math.Max(11, 14*scale), label, fallback)
	if err != nil {
		return err
	}
	defer face.Close()

	glyph := loadCreditsGlyph(ctx, cfg.Canvas.CreditsIcon, max(12, sc(18)))
	padX, padY, gap := sc(11), sc(7), sc(6)
	iconWidth, height := 0, face.Metrics().Height.Ceil()
	if glyph != nil {
		iconWidth = glyph.Bounds().Dx() + gap
		height = max(height, glyph.Bounds().Dy())
	}
	size := image.Pt(font.MeasureString(face, label).Ceil()+2*padX+iconWidth, height+2*padY)
	rect := top.creditsRect(dst.Bounds(), safe, size, sc(12), sc(7), cfg)
	if rect.Empty() {
		return nil
	}

	ink := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	backdrop := cfg.Canvas.CreditsBackdrop
	if backdrop != "none" {
		fill, border, borderWidth := accent, color.NRGBA{}, 0
		fill.A = 245
		if backdrop == "frosted" {
			fill = color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 220}
			border, borderWidth = color.NRGBA{R: 255, G: 255, B: 255, A: 86}, sc(1)
		}
		paintCanvasPlate(dst, rect, sc(8), fill, border, borderWidth)
		ink = readableInk(fill)
	}
	textRect := image.Rect(rect.Min.X+padX+iconWidth, rect.Min.Y, rect.Max.X-padX, rect.Max.Y)
	if glyph != nil {
		glyphOrigin := image.Pt(rect.Min.X+padX, rect.Min.Y+(rect.Dy()-glyph.Bounds().Dy())/2)
		glyphRect := image.Rectangle{Min: glyphOrigin, Max: glyphOrigin.Add(glyph.Bounds().Size())}
		draw.DrawMask(dst, glyphRect, image.NewUniform(ink), image.Point{}, glyph, glyph.Bounds().Min, draw.Over)
	}
	drawAlignedText(dst, face, label, textRect, 0, "center", ink, backdrop == "none")
	return nil
}

// Place the badge inside the release frame and beside or below the top marks.
func (top topZonePlan) creditsRect(bounds, safe image.Rectangle, size image.Point, margin, gap int, cfg Settings) image.Rectangle {
	area := bounds.Inset(margin)
	if !safe.Empty() {
		area = area.Intersect(safe)
	}
	if size.X > area.Dx() || size.Y > area.Dy() {
		return image.Rectangle{}
	}
	var occupied []image.Rectangle
	for _, slot := range [...]struct {
		id   string
		rect image.Rectangle
	}{
		{"ribbon", top.ribbonRect},
		{"marks", top.qualityRect},
		{"age", top.standaloneAgeRect},
	} {
		p := cfg.Canvas.objectPlacement(slot.id)
		if !slot.rect.Empty() && !p.Hidden && (p.Opacity == nil || *p.Opacity > 0) {
			occupied = append(occupied, slot.rect)
		}
	}
	ys := []int{area.Min.Y}
	for _, r := range occupied {
		if y := r.Max.Y + gap; y > area.Min.Y {
			ys = append(ys, y)
		}
	}
	slices.Sort(ys)
	for _, y := range ys {
		for _, x := range []int{area.Max.X - size.X, area.Min.X} {
			r := image.Rect(x, y, x+size.X, y+size.Y)
			if !r.In(area) {
				continue
			}
			blocked := false
			for _, mark := range occupied {
				blocked = blocked || r.Overlaps(mark.Inset(-gap))
			}
			if !blocked {
				return r
			}
		}
	}
	return image.Rectangle{}
}
