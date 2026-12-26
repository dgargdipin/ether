package overlays

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"testing"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestStudioCleanRuleClearsInheritedLayers(t *testing.T) {
	base, _ := ApplyPreset(Settings{}, "logoless_border")
	base.Rules = []StyleRule{{ID: "kids", Library: "Kids", Preset: "clean_posters"}}
	got := ResolveSettings(base, "Kids", "plex")
	if got.Layers.hasFraming() || (PosterElements{}).hasVisualContent(got, false) {
		t.Fatalf("scoped clean design kept global layers: %+v", got.Layers)
	}
	if !ResolveSettings(base, "Movies", "plex").Layers.hasFraming() {
		t.Fatal("clean rule changed an unrelated library")
	}
}

func TestStudioExistingCustomLookTakesPrecedence(t *testing.T) {
	for _, id := range []string{"dark_matte", "logoless_clean", "logoless_border"} {
		t.Run(id, func(t *testing.T) {
			base := Settings{
				CustomPresets: []Preset{{ID: id, Name: "Saved look", Override: StyleOverride{Accent: "#deca11"}}},
				Rules:         []StyleRule{{ID: "kids", Library: "Kids", Preset: id}},
			}
			base = normalizeSettings(base)
			if err := validateSettings(base); err != nil {
				t.Fatal(err)
			}
			if got := ResolveSettings(base, "Kids", "plex"); got.Accent != "#deca11" {
				t.Fatalf("custom look replaced with built-in: %+v", got)
			}
			base.CustomPresets = nil
			if got := ResolveSettings(base, "Kids", "plex"); got.ArtworkMode == "" {
				t.Fatal("built-in lookup failed without a custom preset")
			}
		})
	}
	if err := validateSettings(normalizeSettings(Settings{CustomPresets: []Preset{{ID: "clean_posters", Name: "Collision"}}})); err == nil {
		t.Fatal("previously reserved preset ID accepted")
	}
}

func TestStudioFadeOnlyShadeIsVisible(t *testing.T) {
	band := &ShadeBand{Height: .4, Opacity: .8}
	for _, layers := range []*DesignLayers{{TopShade: band}, {BottomShade: band}} {
		cfg := Settings{Canvas: &CanvasDesign{}, Layers: layers}
		if !cfg.hasDesign() || !(PosterElements{}).hasVisualContent(cfg, false) {
			t.Fatalf("fade with no matte ignored: %+v", layers)
		}
	}
}

func TestStudioLandscapeDeliveryFitsVerifiedArtworkInsideBorder(t *testing.T) {
	title := &core.Title{Key: core.MovieKey(42), Type: core.TypeMovie, BackdropPath: "/image.png"}
	db := store.OpenTest(t)
	cfg := Settings{
		Enabled: true, ArtworkMode: ArtworkModeOriginal,
		Canvas: &CanvasDesign{LandscapeLook: &landscapelook.Settings{Shade: "off"}},
		Layers: &DesignLayers{Border: &BorderLayer{Width: 40, Color: "#ffffff"}},
	}
	src := image.NewRGBA(image.Rect(0, 0, 640, 360))
	draw.Draw(src, src.Bounds(), image.NewUniform(color.RGBA{G: 255, A: 255}), image.Point{}, draw.Src)
	red := color.RGBA{R: 255, A: 255}
	draw.Draw(src, image.Rect(0, 0, 640, 10), image.NewUniform(red), image.Point{}, draw.Src)
	var data bytes.Buffer
	if err := png.Encode(&data, src); err != nil {
		t.Fatal(err)
	}
	verified := false
	s := New(db, Options{
		Images: &studioFakeImages{},
		OwnerArtwork: func(context.Context, *core.Title, string) ([]byte, string, error) {
			return data.Bytes(), "image/png", nil
		},
		MediuxAttribution: func(_ context.Context, _ *core.Title, kind string, input []byte) *artwork.MediuxAttribution {
			if verified && kind == "backdrop" && bytes.Equal(input, data.Bytes()) {
				return &artwork.MediuxAttribution{Revision: "current"}
			}
			return nil
		},
	})
	defer s.Close()
	if err := s.SaveSettings(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	// Identical bytes can be a manual upload or applied artwork. Exercise both
	// orders through the same service so an ordinary cached crop cannot win.
	for _, active := range []bool{false, true, false} {
		verified = active
		out, _, err := s.LandscapeCard(t.Context(), nil, title, "en", 640)
		if err != nil {
			t.Fatal(err)
		}
		frame, err := png.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatal(err)
		}
		inset := cfg.Layers.Border.inset(frame.Bounds())
		if got := color.RGBAModel.Convert(frame.At(320, inset+2)); (got == red) != active {
			t.Fatalf("verified=%t, pixel inside border = %v, inset=%d", active, got, inset)
		}
	}
}
