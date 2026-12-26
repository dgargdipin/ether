package overlays

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func encodeTestPNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func solidTestBackdrop(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	return encodeTestPNG(t, img)
}

func TestWideCardCompositesLogoAndCachesDurably(t *testing.T) {
	ctx := context.Background()
	backdrop := solidTestBackdrop(t, 160, 90, color.RGBA{30, 120, 210, 255})

	// Transparent PNG with a bright magenta emblem in its opaque region.
	logoImg := image.NewNRGBA(image.Rect(0, 0, 120, 40))
	for y := 4; y < 36; y++ {
		for x := 4; x < 116; x++ {
			logoImg.SetNRGBA(x, y, color.NRGBA{R: 250, G: 40, B: 220, A: 255})
		}
	}
	logo := encodeTestPNG(t, logoImg)

	opts := Options{CacheDir: t.TempDir(), MemoryCacheBytes: -1}
	s := New(nil, opts)

	data, ct, err := s.WideCard(ctx, backdrop, logo, "Arrival")
	if err != nil || ct != "image/jpeg" {
		t.Fatalf("WideCard with logo: ct=%s err=%v", ct, err)
	}
	got, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if got.Bounds() != image.Rect(0, 0, 960, 540) {
		t.Fatalf("bounds=%v, want 960x540", got.Bounds())
	}

	// Upper-right backdrop stays vivid and untouched by the bottom scrim.
	ur, ug, ub, _ := got.At(840, 100).RGBA()
	if ur > 60*257 || ug < 95*257 || ub < 185*257 {
		t.Fatalf("upper-right backdrop altered: rgb=(%d,%d,%d)", ur>>8, ug>>8, ub>>8)
	}

	// Logo pixels appear in the bottom-left safe zone.
	logoPixels := 0
	for y := 300; y < 520; y++ {
		for x := 30; x < 620; x++ {
			r, g, b, _ := got.At(x, y).RGBA()
			if r > 200*257 && g < 90*257 && b > 170*257 {
				logoPixels++
			}
		}
	}
	if logoPixels < 500 {
		t.Fatalf("expected composited logo pixels in bottom-left, got %d", logoPixels)
	}

	// Durable cache survives service restart with byte-identical output.
	warm, _, err := New(nil, opts).WideCard(ctx, backdrop, logo, "Arrival")
	if err != nil || !bytes.Equal(data, warm) {
		t.Fatalf("durable cache restart differed: err=%v", err)
	}

	// Cache key distinguishes logo vs no-logo and different titles.
	noLogo, _, err := s.WideCard(ctx, backdrop, nil, "Arrival")
	if err != nil || bytes.Equal(data, noLogo) {
		t.Fatalf("cache collision between logo and no-logo: err=%v", err)
	}
	otherTitle, _, err := s.WideCard(ctx, backdrop, nil, "Dune")
	if err != nil || bytes.Equal(noLogo, otherTitle) {
		t.Fatalf("cache collision between different titles: err=%v", err)
	}
}

func TestWideCardTypographyFallbackWithoutLogo(t *testing.T) {
	ctx := context.Background()
	backdrop := solidTestBackdrop(t, 160, 90, color.RGBA{40, 95, 160, 255})
	s := New(nil, Options{CacheDir: t.TempDir()})

	for _, tc := range []struct {
		name  string
		logo  []byte
		title string
	}{
		{name: "no_logo", logo: nil, title: "Blade Runner 2049"},
		{name: "corrupt_logo", logo: []byte("not-a-valid-image"), title: "Blade Runner 2049"},
		{name: "long_title", logo: nil, title: "The Extraordinary Adventures of an Extremely Long Cinema Title That Must Wrap Cleanly Onto Two Lines With Ellipsis"},
		{name: "unspaced_long_token", logo: nil, title: "SupercalifragilisticexpialidociousSupercalifragilisticexpialidociousSupercalifragilisticexpialidocious"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, ct, err := s.WideCard(ctx, backdrop, tc.logo, tc.title)
			if err != nil || ct != "image/jpeg" {
				t.Fatalf("WideCard(%s): ct=%s err=%v", tc.name, ct, err)
			}
			got, _, err := image.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if got.Bounds() != image.Rect(0, 0, 960, 540) {
				t.Fatalf("bounds=%v, want 960x540", got.Bounds())
			}
			// Bottom vignette darkens bottom-right area away from the title.
			_, _, brB, _ := got.At(920, 528).RGBA()
			if brB > 70*257 {
				t.Fatalf("missing bottom contrast scrim: b=%d", brB>>8)
			}
			// Crisp white title text pixels render in the bottom-left safe zone.
			whitePixels := 0
			for y := 340; y < 525; y++ {
				for x := 35; x < 760; x++ {
					r, g, b, _ := got.At(x, y).RGBA()
					if r > 220*257 && g > 220*257 && b > 220*257 {
						whitePixels++
					}
				}
			}
			if whitePixels < 150 {
				t.Fatalf("expected white fallback title pixels in bottom-left, got %d", whitePixels)
			}
		})
	}
}
