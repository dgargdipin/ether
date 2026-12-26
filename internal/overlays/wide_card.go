package overlays

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

const wideCardRendererVersion = "widecard-v2"

// WideCard composites a 16:9 backdrop with a smooth bottom contrast scrim and
// either an optional logo (preferred) or a clean bottom-left title fallback.
// It shares the bounded, coalescing durable generated cache with other overlays.
func (s *Service) WideCard(ctx context.Context, backdrop, logo []byte, title string, widths ...int) ([]byte, string, error) {
	const baseWidth = 960
	width := baseWidth
	if len(widths) > 0 && widths[0] > baseWidth {
		width = min(kitimages.PosterWidthBucket(widths[0]), 1920)
	}
	cleanTitle := strings.TrimSpace(title)
	render := func(ctx context.Context) ([]byte, error) {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(backdrop))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 20_000_000 {
			return nil, errors.New("invalid wide card backdrop dimensions")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		backdropImg, err := s.generated.decodeSource(ctx, backdrop)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h := width * 9 / 16
		dst := image.NewRGBA(image.Rect(0, 0, width, h))
		scaleRankedCover(dst, backdropImg)
		paintWideCardScrim(dst)

		scale := func(v int) int { return max(1, v*width/baseWidth) }
		padX := scale(42)
		padY := scale(36)

		if !paintWideCardLogo(dst, logo, padX, padY, max(2, scale(4))) && cleanTitle != "" {
			s.paintWideCardTitle(dst, cleanTitle, padX, padY, width, baseWidth)
		}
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
	_, _ = fmt.Fprintf(hash, "b:%d:", len(backdrop))
	_, _ = hash.Write(backdrop)
	_, _ = fmt.Fprintf(hash, "|l:%d:", len(logo))
	_, _ = hash.Write(logo)
	_, _ = fmt.Fprintf(hash, "|%s:%d:%s:jpeg88", wideCardRendererVersion, width, cleanTitle)
	key := hex.EncodeToString(hash.Sum(nil))
	data, err := s.generated.getVariant(ctx, versionedPosterKey(key, wideDiskVersion), key, render)
	return data, "image/jpeg", err
}

// paintWideCardScrim paints a smooth quadratic bottom contrast vignette over
// the lower half of the 16:9 canvas, keeping upper imagery vivid.
func paintWideCardScrim(dst *image.RGBA) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	startY := h / 2
	span := h - startY
	if w <= 0 || span <= 0 {
		return
	}
	const scrimR, scrimG, scrimB = 8, 11, 18
	for y := startY; y < h; y++ {
		t := float64(y-startY+1) / float64(span)
		a := int(math.Round(218 * t * t))
		if a <= 0 {
			continue
		}
		inv := 255 - a
		rowOff := (y - dst.Rect.Min.Y) * dst.Stride
		for x := 0; x < w; x++ {
			off := rowOff + (x-dst.Rect.Min.X)*4
			dst.Pix[off] = uint8((scrimR*a + int(dst.Pix[off])*inv + 127) / 255)
			dst.Pix[off+1] = uint8((scrimG*a + int(dst.Pix[off+1])*inv + 127) / 255)
			dst.Pix[off+2] = uint8((scrimB*a + int(dst.Pix[off+2])*inv + 127) / 255)
			dst.Pix[off+3] = 255
		}
	}
}

// paintWideCardLogo decodes and composites a transparent logo in the bottom-left
// safe zone with a soft drop shadow. Returns false if logo is absent or invalid.
func paintWideCardLogo(dst *image.RGBA, logo []byte, padX, padY, shadowOff int) bool {
	if len(logo) == 0 {
		return false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(logo))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 20_000_000 {
		return false
	}
	src, _, err := image.Decode(bytes.NewReader(logo))
	if err != nil {
		return false
	}
	srcW, srcH := src.Bounds().Dx(), src.Bounds().Dy()
	if srcW <= 0 || srcH <= 0 {
		return false
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	maxW := max(1, w*58/100)
	maxH := max(1, h*34/100)
	ratio := math.Min(float64(maxW)/float64(srcW), float64(maxH)/float64(srcH))
	drawW := max(1, int(math.Round(float64(srcW)*ratio)))
	drawH := max(1, int(math.Round(float64(srcH)*ratio)))

	scaled := image.NewNRGBA(image.Rect(0, 0, drawW, drawH))
	xdraw.CatmullRom.Scale(scaled, scaled.Bounds(), src, src.Bounds(), draw.Src, nil)

	rect := image.Rect(padX, h-padY-drawH, padX+drawW, h-padY)
	shadowMask := image.NewAlpha(image.Rect(0, 0, drawW, drawH))
	for y := 0; y < drawH; y++ {
		for x := 0; x < drawW; x++ {
			a := scaled.NRGBAAt(x, y).A
			if a > 0 {
				shadowMask.SetAlpha(x, y, color.Alpha{A: uint8((int(a)*165 + 127) / 255)})
			}
		}
	}
	draw.DrawMask(dst, rect.Add(image.Pt(shadowOff, shadowOff)), image.NewUniform(color.RGBA{A: 255}), image.Point{}, shadowMask, image.Point{}, draw.Over)
	draw.Draw(dst, rect, scaled, image.Point{}, draw.Over)
	return true
}

// paintWideCardTitle renders up to 2 wrapped lines of title typography in the
// bottom-left safe zone when no usable logo image is available.
func (s *Service) paintWideCardTitle(dst *image.RGBA, title string, padX, padY, width, baseWidth int) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	maxW := max(1, w*72/100)
	scaleF := float64(width) / float64(baseWidth)

	var chosen font.Face
	var lines []string
	sizes := []float64{44, 40, 36, 32, 28}
	for _, base := range sizes {
		face, err := s.renderFace(math.Max(12, base*scaleF))
		if err != nil {
			continue
		}
		wrapped, truncated := wrapWideCardTitle(face, title, maxW, 2)
		if chosen != nil {
			_ = chosen.Close()
		}
		chosen = face
		lines = wrapped
		if !truncated {
			break
		}
	}
	if chosen == nil || len(lines) == 0 {
		return
	}
	defer chosen.Close()

	metrics := chosen.Metrics()
	descent := metrics.Descent.Ceil()
	lineStep := max(1, int(math.Round(float64(metrics.Height.Ceil())*1.18)))
	lastBaseline := h - padY - descent
	firstBaseline := lastBaseline - (len(lines)-1)*lineStep
	shadowOff := max(2, int(math.Round(3*scaleF)))

	shadowColor := image.NewUniform(color.NRGBA{R: 0, G: 0, B: 0, A: 185})
	textColor := image.NewUniform(color.NRGBA{R: 255, G: 255, B: 255, A: 255})
	for i, line := range lines {
		dot := fixed.P(padX, firstBaseline+i*lineStep)
		shadow := font.Drawer{Dst: dst, Src: shadowColor, Face: chosen, Dot: dot.Add(fixed.P(shadowOff, shadowOff))}
		shadow.DrawString(line)
		fg := font.Drawer{Dst: dst, Src: textColor, Face: chosen, Dot: dot}
		fg.DrawString(line)
	}
}

func wrapWideCardTitle(face font.Face, title string, maxW, maxLines int) ([]string, bool) {
	words := strings.Fields(title)
	if len(words) == 0 || maxLines <= 0 {
		return nil, false
	}
	var lines []string
	current := ""
	for i := 0; i < len(words); i++ {
		w := words[i]
		candidate := w
		if current != "" {
			candidate = current + " " + w
		}
		if font.MeasureString(face, candidate).Ceil() <= maxW {
			current = candidate
			continue
		}
		if len(lines) == maxLines-1 {
			rest := strings.Join(words[i:], " ")
			if current != "" {
				rest = current + " " + rest
			}
			lines = append(lines, fitLineWithEllipsis(face, rest, maxW))
			return lines, true
		}
		if current != "" {
			lines = append(lines, current)
			current = ""
			i--
			continue
		}
		runes := []rune(w)
		cut := len(runes)
		for cut > 1 && font.MeasureString(face, string(runes[:cut])).Ceil() > maxW {
			cut--
		}
		lines = append(lines, string(runes[:cut]))
		if cut < len(runes) {
			words[i] = string(runes[cut:])
			i--
		}
	}
	if current != "" {
		lines = append(lines, current)
	}
	return lines, false
}

func fitLineWithEllipsis(face font.Face, text string, maxW int) string {
	if font.MeasureString(face, text).Ceil() <= maxW {
		return text
	}
	const ellipsis = "…"
	runes := []rune(text)
	for len(runes) > 0 {
		candidate := strings.TrimRight(string(runes), " ") + ellipsis
		if font.MeasureString(face, candidate).Ceil() <= maxW {
			return candidate
		}
		runes = runes[:len(runes)-1]
	}
	return ellipsis
}
