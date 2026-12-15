package service

import (
	"context"
	"image"
	"image/color"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

// Palette holds neutral image corner colours, without protocol serialization flags.
type Palette = frontend.ArtworkPalette

// RenderUltraBlur paints the same four colours Plex provides to its clients.
// Palette selection itself stays in the shared UltraBlur cache and pipeline.
func RenderUltraBlur(colors Palette, transform frontend.ArtworkTransform) ([]byte, string, error) {
	width, height, err := kitimages.CanvasSize(transform.Width, transform.Height, 640, 360, transform.Fit)
	if err != nil {
		return nil, "", core.ErrNotAvailable
	}
	values := [4]string{colors.TopLeft, colors.TopRight, colors.BottomLeft, colors.BottomRight}
	var rgb [4][3]uint8
	for i, value := range values {
		n, err := strconv.ParseUint(value, 16, 24)
		if err != nil || len(value) != 6 {
			return nil, "", core.ErrNotAvailable
		}
		rgb[i] = [3]uint8{uint8(n >> 16), uint8(n >> 8), uint8(n)}
	}
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		fy := float64(y) / float64(max(1, height-1))
		for x := 0; x < width; x++ {
			fx := float64(x) / float64(max(1, width-1))
			var c [3]uint8
			for i := range c {
				top := float64(rgb[0][i])*(1-fx) + float64(rgb[1][i])*fx
				bottom := float64(rgb[2][i])*(1-fx) + float64(rgb[3][i])*fx
				c[i] = uint8(top*(1-fy) + bottom*fy + 0.5)
			}
			img.SetNRGBA(x, y, color.NRGBA{R: c[0], G: c[1], B: c[2], A: 255})
		}
	}
	return kitimages.EncodeRaster(img, transform.Format, transform.Quality)
}

func Transform(data []byte, contentType string, transform frontend.ArtworkTransform) ([]byte, string, error) {
	return kitimages.RasterVariant(context.Background(), nil, data, contentType, transform)
}
