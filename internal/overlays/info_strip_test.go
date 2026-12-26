package overlays

import (
	"bytes"
	"context"
	"image"
	"image/draw"
	"math"
	"testing"

	xdraw "golang.org/x/image/draw"
)

func TestStudioInfoStripKeepsAutomaticBottomAcrossRowCounts(t *testing.T) {
	s := New(nil, Options{})
	t.Cleanup(s.Close)
	cfg := Settings{Ratings: true, Details: true, RatingLayout: RatingLayoutInfoStrip}
	sparse := PosterElements{RatingLabels: []string{"Trakt 81%"}, DetailParts: []string{"2024", "167m"}}
	dense := PosterElements{
		RatingLabels: []string{"RT 83%", "IMDb 80%", "Trakt 78%", "Metacritic 74%"},
		DetailParts:  []string{"2021", "155m"},
	}
	for _, tc := range []struct {
		name   string
		bounds image.Rectangle
	}{
		{"two to three", image.Rect(0, 0, 500, 750)},
		{"taller source at a smaller width", image.Rect(0, 0, 300, 500)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scale := float64(tc.bounds.Dx()) / 500
			bottom := tc.bounds.Max.Y - int(math.Round(16*scale))
			rowHeight := int(math.Round(31 * scale))
			for _, example := range []struct {
				name     string
				elements PosterElements
				rows     int
			}{
				{"one row", sparse, 1},
				{"two rows", dense, 2},
			} {
				t.Run(example.name, func(t *testing.T) {
					layer := image.NewRGBA(tc.bounds)
					if err := s.paintStudio(context.Background(), layer, example.elements, nil, nil, cfg); err != nil {
						t.Fatal(err)
					}
					if got := alphaBounds(layer).Max.Y; got != tc.bounds.Max.Y {
						t.Fatalf("strip shading ends at y=%d, want poster edge y=%d", got, tc.bounds.Max.Y)
					}
					// The dark gradient cannot exceed this red value. Count actual
					// rating or detail ink in the footer rows, starting at the bottom.
					for row := 0; row <= example.rows; row++ {
						rowBottom := bottom - row*rowHeight
						hasInk := false
						for y := rowBottom - rowHeight; y < rowBottom && !hasInk; y++ {
							for x := range tc.bounds.Dx() {
								if layer.RGBAAt(x, y).R > 200 {
									hasInk = true
									break
								}
							}
						}
						if want := row < example.rows; hasInk != want {
							t.Fatalf("text ink in row %d from bottom = %v, want %v", row, hasInk, want)
						}
					}
				})
			}
		})
	}
}

func TestStudioInfoStripHonorsExplicitTopPositionAndScale(t *testing.T) {
	s := New(nil, Options{})
	t.Cleanup(s.Close)
	const width, height = 500, 750
	const scale = 0.75
	elements := PosterElements{RatingLabels: []string{"Trakt 79%"}, DetailParts: []string{"2026", "126m"}}
	cfg := Settings{Ratings: true, Details: true, RatingLayout: RatingLayoutInfoStrip}
	render := func(cfg Settings) *image.RGBA {
		layer := image.NewRGBA(image.Rect(0, 0, width, height))
		if err := s.paintStudio(context.Background(), layer, elements, nil, nil, cfg); err != nil {
			t.Fatal(err)
		}
		return layer
	}
	automatic := render(cfg)
	auto := alphaBounds(automatic)
	if auto.Empty() || auto.Max.Y != height {
		t.Fatalf("automatic strip bounds = %v, want visible strip at poster edge", auto)
	}
	x, y := 0.1, 0.6
	cfg.Canvas = &CanvasDesign{Objects: map[string]ObjectPlacement{
		"ratings": {X: &x, Y: &y},
	}}
	left, top := int(x*width), int(y*height)
	placed := image.Rect(left, top, left+auto.Dx(), top+auto.Dy()).Intersect(automatic.Bounds())
	if got := alphaBounds(render(cfg)); got != placed {
		t.Fatalf("positioned strip bounds = %v, want %v", got, placed)
	}
	// Resampling can make the first visible row transparent, so compare the
	// scaled pixels at the configured origin as well as the unscaled bounds.
	widthScaled := int(math.Round(float64(auto.Dx()) * scale))
	heightScaled := int(math.Round(float64(auto.Dy()) * scale))
	target := image.Rect(left, top, left+widthScaled, top+heightScaled)
	expected := image.NewRGBA(automatic.Bounds())
	xdraw.CatmullRom.Scale(expected, target, automatic.SubImage(auto), auto, draw.Over, nil)
	cfg.Canvas.Objects["ratings"] = ObjectPlacement{X: &x, Y: &y, Scale: scale}
	if got := render(cfg); !bytes.Equal(got.Pix, expected.Pix) {
		t.Fatalf("scaled strip raster differs at %v (ink bounds %v, want %v)", target, alphaBounds(got), alphaBounds(expected))
	}
}
