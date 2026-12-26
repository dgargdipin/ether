package overlays

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
)

func TestLandscapeLookUsesEditableStudioLayers(t *testing.T) {
	s := New(nil, Options{})
	art := makeTestPosterJPEG(t, 500, 750, color.RGBA{R: 128, G: 128, B: 128, A: 255})
	logo := makeTestLogoPNG(t, 240, 90)
	content := PosterElements{Genre: "Drama", Year: 2025, NumericScore: 8.6}
	cfg := normalizeSettings(Settings{
		Status: true, RibbonShape: RibbonShapePill, RibbonTrigger: RibbonTriggerCustom, RibbonText: "New Season",
		Details: true, Ratings: true, ArtworkMode: ArtworkModeTextless,
		Canvas: &CanvasDesign{LandscapeLook: &landscapelook.Settings{Shade: "black"}},
	})
	ctx := context.Background()

	portrait, err := s.renderStudioPoster(ctx, art, content, nil, logo, cfg, 500)
	if err != nil {
		t.Fatal(err)
	}
	if p, format, err := image.DecodeConfig(bytes.NewReader(portrait)); err != nil || format != "jpeg" || p.Height != 750 {
		t.Fatalf("portrait changed with landscape treatment: %+v, %s, %v", p, format, err)
	}
	cfg.landscapeTarget = true
	cp := &canvasPreview{landscape: true}
	work := context.WithValue(ctx, canvasPreviewKey{}, cp)
	landscape, err := s.renderStudioPoster(work, art, content, nil, logo, cfg, 500)
	if err != nil {
		t.Fatal(err)
	}
	if p, format, err := image.DecodeConfig(bytes.NewReader(landscape)); err != nil || format != "png" || p.Height != 281 {
		t.Fatalf("landscape result: %+v, %s, %v", p, format, err)
	}
	if cp.Width != 500 || cp.Height != 281 || !strings.HasPrefix(cp.Base, "data:image/png;") {
		t.Fatalf("incorrect preview canvas: %dx%d", cp.Width, cp.Height)
	}
	for _, id := range []string{"landscape-shade", "logo", "ribbon", "ratings"} {
		found := false
		for _, layer := range cp.Layers {
			if layer.ID == id {
				found = layer.Width > 0 && layer.Height > 0 && layer.Src != ""
			}
		}
		if !found {
			t.Errorf("preview lacks editable %s layer", id)
		}
	}
}
