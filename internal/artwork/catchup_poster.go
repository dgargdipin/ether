package artwork

import (
	"bytes"
	"image"
	"image/jpeg"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"golang.org/x/image/draw"
)

// CatchUpPortrait fits guide artwork into a 2:3 poster while retaining the
// unmodified source for clients that want a landscape still.
func CatchUpPortrait(data []byte) ([]byte, string, error) {
	src, err := decodeCatchUpImage(data)
	if err != nil {
		return nil, "", err
	}
	b := src.Bounds()
	width := max(2, min(500, b.Dx(), b.Dy()*2/3)&^1)
	dst := image.NewRGBA(image.Rect(0, 0, width, width*3/2))
	cover(dst, src, 0.5)
	return encodeCatchUpPoster(dst)
}

// CatchUpPosterWithLogo fits a station mark above the generated title.
func CatchUpPosterWithLogo(poster, logo []byte) ([]byte, string, error) {
	mark, err := decodeCatchUpImage(logo)
	if err != nil {
		return nil, "", err
	}
	base, err := decodeCatchUpImage(poster)
	if err != nil {
		return nil, "", err
	}
	b := base.Bounds()
	dst := image.NewRGBA(b)
	draw.Draw(dst, b, base, b.Min, draw.Src)
	m := mark.Bounds()
	width, height := b.Dx()*3/5, b.Dy()/5
	if width*m.Dy() > height*m.Dx() {
		width = max(1, height*m.Dx()/m.Dy())
	} else {
		height = max(1, width*m.Dy()/m.Dx())
	}
	x, y := b.Min.X+(b.Dx()-width)/2, b.Min.Y+(b.Dy()*3/10-height)/2
	draw.ApproxBiLinear.Scale(dst, image.Rect(x, y, x+width, y+height), mark, m, draw.Over, nil)
	return encodeCatchUpPoster(dst)
}

func decodeCatchUpImage(data []byte) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || !kitimages.WithinRasterBudget(cfg) {
		return nil, kitimages.ErrDimensions
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	return src, err
}

func encodeCatchUpPoster(img image.Image) ([]byte, string, error) {
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 88}); err != nil {
		return nil, "", err
	}
	return out.Bytes(), "image/jpeg", nil
}
