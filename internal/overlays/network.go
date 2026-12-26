package overlays

import (
	"bytes"
	"context"
	"crypto/sha256"
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/onair/fonts"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
)

var showStatusFont, _ = fonts.Parse("notosans")

func supportsLabel(face font.Face, label string) bool {
	for _, glyph := range label {
		if _, ok := face.GlyphAdvance(glyph); !ok {
			return false
		}
	}
	return true
}

func (s *Service) ribbonFace(size float64, label, fallback string) (font.Face, string, error) {
	face, err := s.renderFace(size)
	if err != nil || fallback == "" || supportsLabel(face, label) {
		return face, label, err
	}
	if showStatusFont != nil {
		extra, err := opentype.NewFace(showStatusFont, &opentype.FaceOptions{
			Size: size, DPI: 72, Hinting: font.HintingFull,
		})
		if err == nil {
			if supportsLabel(extra, label) {
				face.Close()
				return extra, label, nil
			}
			extra.Close()
		}
	}
	return face, fallback, nil
}

func showRibbonStatus(t *core.Title, lang string) (label, swatch string) {
	if t.Type != core.TypeShow {
		return "", ""
	}
	switch strings.ToLower(strings.TrimSpace(t.Status)) {
	case "returning series":
		label, swatch = "Returning", "#19734b"
	case "ended":
		label, swatch = "Ended", "#525b69"
	case "canceled", "cancelled":
		label, swatch = "Canceled", "#a63d49"
	case "in production":
		label, swatch = "In production", "#315b9d"
	default:
		return "", ""
	}
	return rowtext.Template(label).Render(rowtext.Locale(lang), label), swatch
}

func (v Settings) hasNetworkLayer() bool {
	if v.Canvas == nil {
		return false
	}
	_, ok := v.Canvas.Objects["network"]
	return ok
}

func (v Settings) networkRibbon() bool {
	return v.RibbonContent == RibbonContentNetwork || v.RibbonContent == RibbonContentNetworkStatus
}

func (v Settings) wantsNetworkArtwork(t *core.Title, preview bool) bool {
	if t.PosterBrand == nil || !core.ValidArtworkPath(t.PosterBrand.LogoPath) ||
		(t.Type != core.TypeShow && t.Type != core.TypeMovie) {
		return false
	}
	visible := func(id string) bool {
		p := v.Canvas.objectPlacement(id)
		return preview || (!p.Hidden && (p.Opacity == nil || *p.Opacity > 0))
	}
	if v.hasNetworkLayer() && visible("network") {
		return true
	}
	return v.Status && v.RibbonShape != RibbonShapeOff && v.networkRibbon() && visible("ribbon") &&
		(v.RibbonTrigger != RibbonTriggerStatus || t.Type == core.TypeShow)
}

func (e *PosterElements) loadNetwork(ctx context.Context, s *Service, t *core.Title, cfg Settings, preview bool) {
	if !cfg.wantsNetworkArtwork(t, preview) {
		return
	}
	ctx = artwork.WithArtworkRole(ctx, "logo")
	path := t.PosterBrand.LogoPath
	var raw []byte
	var err error
	if images, ok := s.o.Images.(interface {
		GetRaster(context.Context, string, int) ([]byte, string, error)
	}); ok {
		raw, _, err = images.GetRaster(ctx, path, 500)
	} else {
		raw, _, err = s.metadataImage(ctx, t, path, 500)
	}
	if err != nil {
		kitimages.MarkNoStore(ctx)
		return
	}
	if !validClearlogo(raw) {
		return
	}
	logo, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return
	}
	pixels := image.NewRGBA(logo.Bounds())
	draw.Draw(pixels, pixels.Bounds(), logo, logo.Bounds().Min, draw.Src)
	if bounds := alphaBounds(pixels); !bounds.Empty() {
		e.networkImage = pixels.SubImage(bounds)
		e.networkDigest = sha256.Sum256(raw)
	}
}

func fitNetworkLogo(img image.Image, box image.Rectangle) image.Rectangle {
	ratio := math.Min(float64(box.Dx())/float64(img.Bounds().Dx()), float64(box.Dy())/float64(img.Bounds().Dy()))
	w := max(1, int(math.Round(float64(img.Bounds().Dx())*ratio)))
	h := max(1, int(math.Round(float64(img.Bounds().Dy())*ratio)))
	x, y := box.Min.X+(box.Dx()-w)/2, box.Min.Y+(box.Dy()-h)/2
	return image.Rect(x, y, x+w, y+h)
}

func drawNetworkLogo(dst *image.RGBA, img image.Image, rect image.Rectangle, ink color.NRGBA) {
	if ink.A == 0 {
		xdraw.CatmullRom.Scale(dst, rect, img, img.Bounds(), draw.Over, nil)
		return
	}
	mask := image.NewAlpha(rect)
	xdraw.CatmullRom.Scale(mask, rect, img, img.Bounds(), draw.Src, nil)
	draw.DrawMask(dst, rect, image.NewUniform(ink), image.Point{}, mask, rect.Min, draw.Over)
}

func posterAreaColor(base *image.RGBA, rect image.Rectangle) color.NRGBA {
	rect = rect.Intersect(base.Bounds())
	if rect.Empty() {
		return color.NRGBA{}
	}
	var r, g, b, count int
	for y := rect.Min.Y; y < rect.Max.Y; y += max(1, rect.Dy()/12) {
		for x := rect.Min.X; x < rect.Max.X; x += max(1, rect.Dx()/12) {
			p := base.RGBAAt(x, y)
			r += int(p.R)
			g += int(p.G)
			b += int(p.B)
			count++
		}
	}
	return color.NRGBA{R: uint8(r / count), G: uint8(g / count), B: uint8(b / count), A: 255}
}

func networkLayer(base *image.RGBA, img image.Image, canvas *CanvasDesign, tint, accent color.NRGBA, scale float64) func(*image.RGBA) error {
	sc := func(n float64) int { return max(1, int(math.Round(n*scale))) }
	logo := fitNetworkLogo(img, image.Rect(0, 0, sc(104), sc(48)))
	margin := sc(18)
	logo = logo.Sub(logo.Min).Add(image.Pt(margin, margin))
	rect := logo
	var fill color.NRGBA
	switch canvas.NetworkBackdrop {
	case "frosted":
		fill = tint
		fill.A = 214
	case "filled":
		fill = accent
		fill.A = 242
	}
	if fill.A > 0 {
		rect = logo.Inset(-sc(8))
	}

	var ink color.NRGBA
	switch canvas.NetworkColor {
	case "white":
		ink = color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	case "black":
		ink = color.NRGBA{A: 255}
	case "auto":
		p := canvas.objectPlacement("network")
		x, y := rect.Min.X, rect.Min.Y
		if p.X != nil {
			x = int(math.Round(*p.X * float64(base.Bounds().Dx())))
		}
		if p.Y != nil {
			y = int(math.Round(*p.Y * float64(base.Bounds().Dy())))
		}
		factor := p.Scale
		if factor <= 0 {
			factor = 1
		}
		sample := image.Rect(
			x+int(float64(logo.Min.X-rect.Min.X)*factor),
			y+int(float64(logo.Min.Y-rect.Min.Y)*factor),
			x+int(float64(logo.Max.X-rect.Min.X)*factor),
			y+int(float64(logo.Max.Y-rect.Min.Y)*factor),
		)
		background := posterAreaColor(base, sample)
		if fill.A > 0 {
			a := int(fill.A)
			mix := func(f, b uint8) uint8 { return uint8((int(f)*a + int(b)*(255-a)) / 255) }
			background = color.NRGBA{R: mix(fill.R, background.R), G: mix(fill.G, background.G), B: mix(fill.B, background.B), A: 255}
		}
		ink = color.NRGBA{A: 255}
		if readableInk(background).R > 128 {
			ink.R, ink.G, ink.B = 255, 255, 255
		}
	}
	return func(dst *image.RGBA) error {
		if fill.A > 0 {
			radius := max(8, min(rect.Dy()/2, sc(12)))
			if canvas.NetworkBackdrop == "frosted" {
				paintCanvasPlate(dst, rect, radius, fill, color.NRGBA{R: 255, G: 255, B: 255, A: 86}, 1)
			} else {
				paintCanvasPlate(dst, rect, radius, fill, color.NRGBA{}, 0)
			}
		}
		drawNetworkLogo(dst, img, logo, ink)
		return nil
	}
}

func drawRibbonContent(dst *image.RGBA, face font.Face, label string, logo image.Image, rect image.Rectangle, ink color.NRGBA, scale float64) {
	if logo != nil {
		box := rect.Inset(max(2, int(math.Round(4*scale))))
		if width := max(24, int(math.Round(88*scale))); box.Dx() > width {
			box.Min.X += (box.Dx() - width) / 2
			box.Max.X = box.Min.X + width
		}
		if label != "" {
			labelHeight := face.Metrics().Height.Ceil()
			box.Max.Y -= labelHeight
			rect.Min.Y = box.Max.Y
		}
		if !box.Empty() {
			box = fitNetworkLogo(logo, box)
			drawNetworkLogo(dst, logo, box, ink)
		}
	}
	if label != "" {
		drawCenteredText(dst, face, fitStudioLabel(face, label, rect.Dx()), rect, ink)
	}
}
