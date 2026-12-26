package overlays

import (
	"image"
	"image/color"
	"image/draw"
	"testing"
)

// Frosted parts must keep working where a layer is drawn on an empty canvas
// (the editor's preview), and draw the same pixels there as on the poster.
func TestExactLayersDrawOnEmptyCanvas(t *testing.T) {
	art := image.NewRGBA(image.Rect(0, 0, 500, 750))
	draw.Draw(art, art.Bounds(), image.NewUniform(color.NRGBA{28, 66, 47, 255}), image.Point{}, draw.Src)
	l := normalizeDesignLayers(&DesignLayers{
		Font:        "inter",
		BottomShade: &ShadeBand{Height: .4, Opacity: .8, Tint: "poster", Fade: "smooth", Frost: 1},
		Notch:       &NotchLayer{},
		Sash:        &SashLayer{Length: 1.15, Thickness: .12, Fill: "poster"},
		Marks:       &MarksLayer{X: .05, Y: .05},
		Info: &InfoLine{Kind: "bar", Fields: []string{"year", "genre", "rating"}, Size: .066,
			Plate: &BarPlate{Height: .08}},
	})
	if err := validateDesignLayers(l); err != nil {
		t.Fatal(err)
	}
	s := &Service{}
	colors := readArtColors(art, l.Tint)
	for name, paint := range map[string]func(dst, under *image.RGBA) error{
		"shade": func(d, u *image.RGBA) error { paintShadeBands(d, u, l, colors, true); return nil },
		"notch": func(d, u *image.RGBA) error { return s.paintNotch(d, u, l, colors, "New Season") },
		"sash":  func(d, u *image.RGBA) error { return s.paintSash(d, l, colors, "New Season") },
		"marks": func(d, u *image.RGBA) error { return s.paintMarks(d, l, []string{"4K", "DV"}) },
		"bar":   func(d, u *image.RGBA) error { return s.paintBarLine(d, u, l, colors, "Drama", 2025, 86) },
	} {
		direct := image.NewRGBA(art.Bounds())
		copy(direct.Pix, art.Pix)
		if err := paint(direct, direct); err != nil {
			t.Fatal(name, err)
		}
		layer := image.NewRGBA(art.Bounds())
		if err := paint(layer, art); err != nil {
			t.Fatal(name, err)
		}
		if alphaBounds(layer).Empty() {
			t.Fatalf("%s drew nothing on an empty canvas", name)
		}
		placed := image.NewRGBA(art.Bounds())
		copy(placed.Pix, art.Pix)
		draw.Draw(placed, placed.Bounds(), layer, image.Point{}, draw.Over)
		for i := range placed.Pix {
			if d := int(placed.Pix[i]) - int(direct.Pix[i]); d < -4 || d > 4 {
				t.Fatalf("%s: pixel %d differs by %d between canvas and poster", name, i/4, d)
			}
		}
	}
}

func TestPosterColourPicks(t *testing.T) {
	art := image.NewRGBA(image.Rect(0, 0, 500, 750))
	fill := func(r image.Rectangle, c color.NRGBA) {
		draw.Draw(art, r, image.NewUniform(c), image.Point{}, draw.Src)
	}
	red, blue := color.NRGBA{160, 48, 48, 255}, color.NRGBA{48, 80, 160, 255}
	fill(image.Rect(0, 0, 250, 750), red)
	fill(image.Rect(250, 0, 500, 750), blue)
	l, r := readArtColors(art, nil).pair(0, 1, 0)
	if l.nrgba() != red || r.nrgba() != blue {
		t.Fatalf("pair = %v %v, want red then blue as they lie", l.nrgba(), r.nrgba())
	}
	fill(art.Bounds(), color.NRGBA{120, 120, 120, 255})
	c := readArtColors(art, nil).glassColor("vivid", 1)
	if hi, lo := c.maxMin(); hi != lo {
		t.Fatalf("grey art gave coloured glass %v", c.nrgba())
	}
}
