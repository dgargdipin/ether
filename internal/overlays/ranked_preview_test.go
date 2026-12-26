package overlays

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend/kit/rankedstyle"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font/opentype"
)

func TestRankedPortraitPreview(t *testing.T) {
	output := os.Getenv("ETHER_RANKED_PREVIEW_DIR")
	if output == "" {
		t.Skip("set ETHER_RANKED_PREVIEW_DIR to render the portrait style previews")
	}
	if err := os.MkdirAll(output, 0o755); err != nil {
		t.Fatal(err)
	}

	palette := [][3]color.RGBA{
		{{10, 17, 43, 255}, {34, 74, 106, 255}, {118, 152, 171, 255}},      // Dark blue
		{{251, 250, 239, 255}, {249, 225, 183, 255}, {223, 164, 113, 255}}, // Bright cream
		{{109, 43, 88, 255}, {224, 114, 89, 255}, {255, 189, 111, 255}},    // Sunset with title
	}
	sources := make([][]byte, 0, len(palette))
	for i, colors := range palette {
		poster := rankedPreviewPoster(colors)
		if i == 2 {
			parsed, err := opentype.Parse(rankDisplayFont)
			if err != nil {
				t.Fatal(err)
			}
			face, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: 55, DPI: 72})
			if err != nil {
				t.Fatal(err)
			}
			drawCenteredText(poster, face, "NORTHBOUND", image.Rect(0, 630, 500, 735), color.NRGBA{R: 255, G: 245, B: 220, A: 255})
			_ = face.Close()
		}
		var encoded bytes.Buffer
		if err := png.Encode(&encoded, poster); err != nil {
			t.Fatal(err)
		}
		sources = append(sources, encoded.Bytes())
	}

	service := New(nil, Options{CacheDir: t.TempDir()})
	styles := []struct {
		layout   string
		filename string
	}{
		{rankedstyle.Corner, "top10-corner.png"},
		{rankedstyle.Caption, "top10-caption.png"},
		{rankedstyle.Edge, "top10-edge.png"},
	}
	ranks := []int{1, 3, 10}
	const (
		viewWidth, viewHeight = 1440, 900
		cardWidth, cardHeight = 144, 216
		gap                   = 12
	)
	count := len(ranks) * len(sources)
	rowWidth := count*cardWidth + (count-1)*gap
	startX, top := (viewWidth-rowWidth)/2, (viewHeight-cardHeight)/2
	for _, style := range styles {
		canvas := image.NewRGBA(image.Rect(0, 0, viewWidth, viewHeight))
		draw.Draw(canvas, canvas.Bounds(), image.NewUniform(color.RGBA{31, 31, 31, 255}), image.Point{}, draw.Src)
		for group, source := range sources {
			for i, rank := range ranks {
				data, _, err := service.ranked(context.Background(), source, rank, style.layout, cardWidth)
				if err != nil {
					t.Fatalf("%s, poster %d, rank %d: %v", style.filename, group, rank, err)
				}
				poster, _, err := image.Decode(bytes.NewReader(data))
				if err != nil {
					t.Fatal(err)
				}
				x := startX + (group*len(ranks)+i)*(cardWidth+gap)
				rect := image.Rect(x, top, x+cardWidth, top+cardHeight)
				xdraw.CatmullRom.Scale(canvas, rect, poster, poster.Bounds(), draw.Src, nil)
			}
		}
		var encoded bytes.Buffer
		if err := png.Encode(&encoded, canvas); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(output, style.filename), encoded.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// rankedPreviewPoster draws a synthetic landscape from a sky, sun and ridges.
func rankedPreviewPoster(colors [3]color.RGBA) *image.RGBA {
	poster := image.NewRGBA(image.Rect(0, 0, 500, 750))
	for y := 0; y < 750; y++ {
		for x := 0; x < 500; x++ {
			sky := float64(y) / 750
			ridge := 440 + 65*math.Sin(float64(x)/80) + 35*math.Cos(float64(x)/32)
			foreground := 570 + 40*math.Cos(float64(x)/71)
			c := color.RGBA{
				R: uint8(float64(colors[0].R)*(1-sky) + float64(colors[1].R)*sky),
				G: uint8(float64(colors[0].G)*(1-sky) + float64(colors[1].G)*sky),
				B: uint8(float64(colors[0].B)*(1-sky) + float64(colors[1].B)*sky),
				A: 255,
			}
			dx, dy := x-310, y-240
			switch {
			case float64(y) >= foreground:
				c = colors[0]
			case float64(y) >= ridge:
				c = colors[1]
			case dx*dx+dy*dy < 95*95:
				c = colors[2]
			}
			poster.SetRGBA(x, y, c)
		}
	}
	return poster
}
