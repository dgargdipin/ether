package overlays

import (
	"image"
	"image/color"
	"image/draw"
	"strconv"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

func paintRankedCorner(dst *image.RGBA, rank int) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	margin, height := w*4/100, h*11/100
	width := w * 12 / 100
	if rank == 10 {
		width = w * 17 / 100
	}
	chip := image.Rect(margin, margin, margin+width, margin+height)
	radius := w * 3 / 100
	rounded(dst, chip, radius, color.NRGBA{A: 179})
	drawRoundedFrame(dst, chip, radius, max(1, w/333), color.NRGBA{R: 255, G: 255, B: 255, A: 92})

	mask := rankedGlyph(rank, width-w*4/100, height*3/5)
	if mask != nil {
		at := chip.Min.Add(image.Pt((width-mask.Rect.Dx())/2, (height-mask.Rect.Dy())/2))
		draw.DrawMask(dst, mask.Rect.Add(at), image.White, image.Point{}, mask, image.Point{}, draw.Over)
	}
}

func paintRankedCaption(dst *image.RGBA, rank int) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	start := h * 78 / 100
	for y := start; y < h; y++ {
		// Ease in the darkness quickly enough to back the top of the glyph.
		remaining := float64(h-1-y) / float64(h-1-start)
		alpha := uint8(153 * (1 - remaining*remaining*remaining*remaining))
		draw.Draw(dst, image.Rect(0, y, w, y+1), image.NewUniform(color.NRGBA{A: alpha}), image.Point{}, draw.Over)
	}
	mask := rankedGlyph(rank, w*24/100, h*16/100)
	if mask != nil {
		at := image.Pt(w*4/100, h-w*3/100-mask.Rect.Dy())
		draw.DrawMask(dst, mask.Rect.Add(at), image.White, image.Point{}, mask, image.Point{}, draw.Over)
	}
}

func paintRankedEdge(dst *image.RGBA, rank int) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	inset := w * 16 / 100
	strip := image.Rect(0, 0, inset, h)

	// Downsample the artwork's left edge before shifting the poster. Scaling
	// it back up spreads the local colors into a soft backdrop for the rank.
	blurred := image.NewRGBA(image.Rect(0, 0, 5, 36))
	xdraw.CatmullRom.Scale(blurred, blurred.Bounds(), dst, strip, draw.Src, nil)
	draw.Draw(dst, image.Rect(inset, 0, w, h), dst, image.Point{}, draw.Src)
	xdraw.BiLinear.Scale(dst, strip, blurred, blurred.Bounds(), draw.Src, nil)
	draw.Draw(dst, strip, image.NewUniform(color.NRGBA{A: 153}), image.Point{}, draw.Over)

	right := inset + w*2/100
	maxWidth := right - w*2/100
	// Allow some horizontal compression so both digits fit in the strip.
	mask := rankedGlyph(rank, maxWidth*3/2, h*28/100)
	if mask == nil {
		return
	}
	if mask.Rect.Dx() > maxWidth {
		narrow := image.NewAlpha(image.Rect(0, 0, maxWidth, mask.Rect.Dy()))
		xdraw.CatmullRom.Scale(narrow, narrow.Bounds(), mask, mask.Bounds(), draw.Src, nil)
		mask = narrow
	}
	at := image.Pt(right-mask.Rect.Dx(), (h-mask.Rect.Dy())/2)
	rect := mask.Rect.Add(at)
	offset := max(1, w/125)
	draw.DrawMask(dst, rect.Add(image.Pt(offset, offset)), image.NewUniform(color.NRGBA{A: 105}), image.Point{}, mask, image.Point{}, draw.Over)
	ink := image.NewUniform(color.NRGBA{R: 255, G: 255, B: 255, A: 230})
	draw.DrawMask(dst, rect, ink, image.Point{}, mask, image.Point{}, draw.Over)
}

// rankedGlyph fits the numeral by its ink bounds so a narrow 1 and a
// double-digit 10 can share the same alignment rules.
func rankedGlyph(rank, maxWidth, maxHeight int) *image.Alpha {
	parsed, err := opentype.Parse(rankDisplayFont)
	if err != nil {
		return nil
	}
	label := strconv.Itoa(rank)
	for size := float64(maxHeight) * 1.4; size >= 1; size *= .97 {
		face, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
		if err != nil {
			return nil
		}
		bounds, _ := font.BoundString(face, label)
		left, top := bounds.Min.X.Floor(), bounds.Min.Y.Floor()
		width, height := bounds.Max.X.Ceil()-left, bounds.Max.Y.Ceil()-top
		if width <= maxWidth && height <= maxHeight {
			mask := image.NewAlpha(image.Rect(0, 0, width, height))
			d := font.Drawer{Dst: mask, Src: image.White, Face: face, Dot: fixed.P(-left, -top)}
			d.DrawString(label)
			_ = face.Close()
			return mask
		}
		_ = face.Close()
	}
	return nil
}
