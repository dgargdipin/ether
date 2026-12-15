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
	"image/jpeg"
	"math"
	"strconv"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

//go:embed anton.ttf
var rankDisplayFont []byte

type rankedLayout uint8

const (
	rankedPortrait rankedLayout = iota
	rankedWide
	rankedInsetPoster
)

// Ranked shares the existing bounded, coalescing durable overlay cache. It is
// invoked only on an authorized image request, never during row construction.
func (s *Service) Ranked(ctx context.Context, source []byte, rank int, wide bool, widths ...int) ([]byte, string, error) {
	layout := rankedPortrait
	if wide {
		layout = rankedWide
	}
	return s.ranked(ctx, source, rank, layout, widths...)
}

// RankedPoster keeps the full-bleed portrait and draws the number inside it.
func (s *Service) RankedPoster(ctx context.Context, source []byte, rank, width int) ([]byte, string, error) {
	return s.ranked(ctx, source, rank, rankedInsetPoster, width)
}

func (s *Service) ranked(ctx context.Context, source []byte, rank int, layout rankedLayout, widths ...int) ([]byte, string, error) {
	if rank < 1 || rank > 10 {
		return nil, "", errors.New("invalid rank")
	}
	wide := layout == rankedWide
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
	render := func(ctx context.Context) ([]byte, error) {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(source))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 20_000_000 {
			return nil, errors.New("invalid ranked poster dimensions")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		img, _, err := image.Decode(bytes.NewReader(source))
		if err != nil {
			return nil, err
		}
		dst := rankedComposite(img, rank, layout, width)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var out bytes.Buffer
		err = jpeg.Encode(&out, dst, &jpeg.Options{Quality: 88})
		return out.Bytes(), err
	}
	if kitimages.NoStore(ctx) {
		data, err := render(ctx)
		return data, "image/jpeg", err
	}
	hash := sha256.New()
	_, _ = hash.Write(source)
	if layout == rankedInsetPoster {
		_, _ = fmt.Fprintf(hash, "ranked-inset-v1:anton:%d:%d:jpeg88", rank, width)
	} else {
		_, _ = fmt.Fprintf(hash, "ranked-v5:anton:%d:%t:%d:jpeg88", rank, wide, width)
	}
	data, err := s.generated.get(ctx, hex.EncodeToString(hash.Sum(nil)), render)
	return data, "image/jpeg", err
}

func rankedComposite(poster image.Image, rank int, layout rankedLayout, w int) *image.RGBA {
	wide := layout == rankedWide
	baseWidth, h := 500, w*3/2
	if wide {
		baseWidth, h = 960, w*9/16
	}
	scale := func(x int) int { return x * w / baseWidth }
	area := func(x0, y0, x1, y1 int) image.Rectangle {
		return image.Rect(scale(x0), scale(y0), scale(x1), scale(y1))
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	if layout == rankedInsetPoster {
		scaleRankedCover(dst, poster)
		// Leave room for rounded corners, a modest center crop and the upper
		// right badge. Paint over the poster so both digits stay visible.
		rankedNumber(dst, rank, area(36, 468, 208, 620))
		return dst
	}
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.RGBA{14, 15, 19, 255}), image.Point{}, draw.Src)
	var rect image.Rectangle
	if wide && poster.Bounds().Dx() > poster.Bounds().Dy() {
		// Fill the card from the backdrop and keep a dark rank area legible.
		scaleRankedCover(dst, poster)
		for x := 0; x < w; x++ {
			alpha := uint8(190 * (1 - float64(x)/float64(w)))
			draw.Draw(dst, image.Rect(x, 0, x+1, h), image.NewUniform(color.NRGBA{A: alpha}), image.Point{}, draw.Over)
		}
		rankedNumber(dst, rank, area(20, 20, 330, 520))
		return dst
	} else if wide {
		rect = area(600, 0, 960, 540)
	} else {
		rect = area(180, 270, 500, 750)
		// Downsample before enlargement for a bounded soft background. Darkening
		// and a radial vignette preserve contrast without an empty top band.
		soft := image.NewRGBA(image.Rect(0, 0, 20, 30))
		xdraw.BiLinear.Scale(soft, soft.Bounds(), poster, poster.Bounds(), draw.Src, nil)
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), soft, soft.Bounds(), draw.Src, nil)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				c := dst.RGBAAt(x, y)
				distance := math.Min(1, math.Hypot(float64(x-w/2)/float64(w/2), float64(y-h/2)/float64(h/2)))
				shade := 0.38 - 0.19*distance
				c.R = uint8(float64(c.R) * shade)
				c.G = uint8(float64(c.G) * shade)
				c.B = uint8(float64(c.B) * shade)
				dst.SetRGBA(x, y, c)
			}
		}
	}
	if wide {
		rankedNumber(dst, rank, area(20, 20, 650, 540))
	} else {
		rankedNumber(dst, rank, area(8, 270, 210, 750))
	}
	// Soft shadow belongs behind the poster, not on its title treatment.
	shadow := scale(24)
	for x := max(0, rect.Min.X-shadow); x < rect.Min.X; x++ {
		alpha := uint8(85 * float64(x-(rect.Min.X-shadow)) / float64(shadow))
		draw.Draw(dst, image.Rect(x, rect.Min.Y, rect.Min.X, rect.Max.Y), image.NewUniform(color.NRGBA{A: alpha}), image.Point{}, draw.Over)
	}
	xdraw.CatmullRom.Scale(dst, rect, poster, poster.Bounds(), draw.Over, nil)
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
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), source, bounds, draw.Src, nil)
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
