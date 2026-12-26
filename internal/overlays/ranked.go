package overlays

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"strconv"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rankedstyle"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

//go:embed anton.ttf
var rankDisplayFont []byte

// Ranked shares the existing bounded, coalescing durable overlay cache. It is
// invoked only on an authorized image request, never during row construction.
func (s *Service) Ranked(ctx context.Context, source []byte, rank int, wide bool, widths ...int) ([]byte, string, error) {
	layout := rankedstyle.Portrait
	if wide {
		layout = rankedstyle.Wide
	}
	return s.ranked(ctx, source, rank, layout, widths...)
}

// RankedPoster draws the selected portrait rank treatment.
func (s *Service) RankedPoster(ctx context.Context, source []byte, rank, width int) ([]byte, string, error) {
	return s.ranked(ctx, source, rank, rankedstyle.Portrait, width)
}

func (s *Service) ranked(ctx context.Context, source []byte, rank int, layout string, widths ...int) ([]byte, string, error) {
	if rank < 1 || rank > 10 {
		return nil, "", errors.New("invalid rank")
	}
	wide := layout == rankedstyle.Wide
	baseWidth := 500
	if wide {
		baseWidth = 960
	}
	width := baseWidth
	if len(widths) > 0 && widths[0] > baseWidth {
		width = kitimages.PosterWidthBucket(widths[0])
		if !wide {
			width = min(width, 2666)
		}
	}
	if !wide {
		width = kitimages.PortraitCanvasWidth(ctx, width)
	}
	render := func(ctx context.Context) ([]byte, error) {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(source))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 20_000_000 {
			return nil, errors.New("invalid ranked poster dimensions")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		img, err := s.generated.decodeSource(ctx, source)
		if err != nil {
			return nil, err
		}
		dst := rankedComposite(img, rank, layout, width)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return encodePosterJPEG(dst)
	}
	if kitimages.NoStore(ctx) {
		data, err := s.generated.render(ctx, render)
		return data, "image/jpeg", err
	}
	hash := sha256.New()
	_, _ = hash.Write(source)
	_, _ = fmt.Fprintf(hash, "ranked:%s:%s:anton:%d:%d:jpeg88", rankedstyle.RendererVersion, layout, rank, width)
	key := hex.EncodeToString(hash.Sum(nil))
	data, err := s.generated.getVariant(ctx, versionedPosterKey(key, rankedDiskVersion), key, render)
	return data, "image/jpeg", err
}

func rankedComposite(poster image.Image, rank int, layout string, w int) *image.RGBA {
	wide := layout == rankedstyle.Wide
	baseWidth, h := 500, w*3/2
	if wide {
		baseWidth, h = 960, w*9/16
	}
	scale := func(x int) int { return x * w / baseWidth }
	area := func(x0, y0, x1, y1 int) image.Rectangle {
		return image.Rect(scale(x0), scale(y0), scale(x1), scale(y1))
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	if !wide {
		scaleRankedCover(dst, poster)
		switch layout {
		case rankedstyle.Swell, rankedstyle.Inset:
			paintRankedSwell(dst, rank)
		case rankedstyle.Corner:
			paintRankedCorner(dst, rank)
		case rankedstyle.Caption:
			paintRankedCaption(dst, rank)
		case rankedstyle.Edge:
			paintRankedEdge(dst, rank)
		}
		return dst
	}
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.RGBA{14, 15, 19, 255}), image.Point{}, draw.Src)
	if poster.Bounds().Dx() > poster.Bounds().Dy() {
		// Fill the card from the backdrop and keep a dark rank area legible.
		scaleRankedCover(dst, poster)
		for x := 0; x < w; x++ {
			alpha := uint8(190 * (1 - float64(x)/float64(w)))
			draw.Draw(dst, image.Rect(x, 0, x+1, h), image.NewUniform(color.NRGBA{A: alpha}), image.Point{}, draw.Over)
		}
		rankedNumber(dst, rank, area(20, 20, 330, 520))
		return dst
	}
	rect := area(600, 0, 960, 540)
	rankedNumber(dst, rank, area(20, 20, 650, 540))
	// Soft shadow belongs behind the poster, not on its title treatment.
	shadow := scale(24)
	for x := max(0, rect.Min.X-shadow); x < rect.Min.X; x++ {
		alpha := uint8(85 * float64(x-(rect.Min.X-shadow)) / float64(shadow))
		draw.Draw(dst, image.Rect(x, rect.Min.Y, rect.Min.X, rect.Max.Y), image.NewUniform(color.NRGBA{A: alpha}), image.Point{}, draw.Over)
	}
	scalePoster(dst, rect, poster, poster.Bounds(), draw.Over)
	return dst
}

func scaleRankedCover(dst *image.RGBA, source image.Image) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	bounds := source.Bounds()
	cropW := max(1, bounds.Dy()*w/h)
	cropH := max(1, bounds.Dx()*h/w)
	if cropW < bounds.Dx() {
		bounds.Min.X += (bounds.Dx() - cropW) / 2
		bounds.Max.X = bounds.Min.X + cropW
	} else {
		bounds.Min.Y += (bounds.Dy() - cropH) / 2
		bounds.Max.Y = bounds.Min.Y + cropH
	}
	scalePoster(dst, dst.Bounds(), source, bounds, draw.Src)
}

// Heavy, right-aligned display numerals with an outer stroke and shaded fill.
func rankedNumber(dst *image.RGBA, rank int, area image.Rectangle) {
	parsed, err := opentype.Parse(rankDisplayFont)
	if err != nil {
		return
	}
	text := strconv.Itoa(rank)
	size := float64(area.Dy()) * 1.4
	var face font.Face
	var bounds fixed.Rectangle26_6
	for {
		face, err = opentype.NewFace(parsed, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
		if err != nil {
			return
		}
		bounds, _ = font.BoundString(face, text)
		if (bounds.Max.Y-bounds.Min.Y).Ceil() <= area.Dy()-12 && (bounds.Max.X-bounds.Min.X).Ceil() <= area.Dx()-12 {
			break
		}
		_ = face.Close()
		size *= .97
	}
	defer face.Close()
	x := area.Max.X - 8 - bounds.Max.X.Ceil()
	y := area.Max.Y - 8 - bounds.Max.Y.Ceil()
	radius := max(4, dst.Bounds().Dx()/90)
	mask := image.NewAlpha(dst.Bounds())
	d := font.Drawer{Dst: mask, Face: face, Src: image.White}
	for dy := -radius; dy <= radius; dy++ {
		for dx := -radius; dx <= radius; dx++ {
			if dx*dx+dy*dy <= radius*radius {
				d.Dot = fixed.P(x+dx, y+dy)
				d.DrawString(text)
			}
		}
	}
	draw.DrawMask(dst, dst.Bounds(), image.NewUniform(color.RGBA{205, 209, 220, 255}), image.Point{}, mask, image.Point{}, draw.Over)
	fill := image.NewRGBA(dst.Bounds())
	for y := 0; y < dst.Bounds().Dy(); y++ {
		v := uint8(12 + 27*(1-float64(y)/float64(dst.Bounds().Dy())))
		draw.Draw(fill, image.Rect(0, y, dst.Bounds().Dx(), y+1), image.NewUniform(color.RGBA{v, v + 2, v + 5, 255}), image.Point{}, draw.Src)
	}
	inner := image.NewAlpha(dst.Bounds())
	d.Dst = inner
	d.Dot = fixed.P(x, y)
	d.DrawString(text)
	draw.DrawMask(dst, dst.Bounds(), fill, image.Point{}, inner, image.Point{}, draw.Over)
}
