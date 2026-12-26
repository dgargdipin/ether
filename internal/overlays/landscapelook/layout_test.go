package landscapelook

import (
	"image"
	"image/color"
	"image/draw"
	"testing"
)

func TestMeasuredLandscapePlacement(t *testing.T) {
	logo := image.NewRGBA(image.Rect(0, 0, 800, 260))
	draw.Draw(logo, image.Rect(142, 32, 657, 230), image.White, image.Point{}, draw.Src)
	for _, tt := range []struct {
		settings     Settings
		logo         image.Rectangle
		badge        image.Point
		detailsAlign string
	}{
		{Settings{}, image.Rect(55, 359, 475, 520), image.Pt(55, 42), "right"},
		{Settings{LogoAnchor: "center"}, image.Rect(290, 309, 710, 470), image.Pt(55, 42), "center"},
		{Settings{LogoAnchor: "top-left"}, image.Rect(55, 43, 405, 177), image.Pt(55, 202), "left"},
		{Settings{BadgeAnchor: "bottom-right"}, image.Rect(55, 359, 475, 520), image.Pt(955, 411), "right"},
	} {
		got := Plan(image.Rect(0, 0, 1000, 563), Content{Logo: logo}, tt.settings)
		if got.logoRect != tt.logo || got.badgeAnchor != tt.badge || got.detailsAlign != tt.detailsAlign {
			t.Fatalf("%+v: got logo %v, badge %v, details alignment %s", tt.settings, got.logoRect, got.badgeAnchor, got.detailsAlign)
		}
	}
}

func TestShadePaintsIndependentlyOfUnderlyingLayer(t *testing.T) {
	b := image.Rect(0, 0, 1000, 563)
	src := image.NewRGBA(b)
	draw.Draw(src, b, image.White, image.Point{}, draw.Src)
	l := Plan(b, Content{}, Settings{Shade: "black"})
	p := l.Sample(src)
	layer := image.NewRGBA(b)
	l.PaintShade(layer, p)
	if layer.RGBAAt(500, 332).A != 0 || layer.RGBAAt(500, 562).A != 212 {
		t.Fatal("incorrect shade reach or edge alpha")
	}
	draw.Draw(src, b, layer, image.Point{}, draw.Over)
	if got := src.RGBAAt(500, 562); got != (color.RGBA{43, 43, 43, 255}) {
		t.Fatalf("composited shade is %v", got)
	}
}
