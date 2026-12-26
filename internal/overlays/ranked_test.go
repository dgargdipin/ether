package overlays

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend/kit/rankedstyle"
)

func TestRankedVariantsDurableCache(t *testing.T) {
	ctx := context.Background()
	img := image.NewRGBA(image.Rect(0, 0, 64, 96))
	for y := 0; y < 96; y++ {
		for x := 0; x < 64; x++ {
			img.SetRGBA(x, y, color.RGBA{220, uint8(x), uint8(y), 255})
		}
	}
	var source bytes.Buffer
	if err := png.Encode(&source, img); err != nil {
		t.Fatal(err)
	}
	opts := Options{CacheDir: t.TempDir(), MemoryCacheBytes: -1}
	s := New(nil, opts)
	seen := map[string]bool{}
	for _, wide := range []bool{false, true} {
		for _, rank := range []int{1, 7, 10} {
			data, ct, err := s.Ranked(ctx, source.Bytes(), rank, wide)
			if err != nil || ct != "image/jpeg" {
				t.Fatalf("render: %s %v", ct, err)
			}
			if seen[string(data)] {
				t.Fatal("rank/aspect cache collision")
			}
			seen[string(data)] = true
			config, _, err := image.DecodeConfig(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			w, h := 500, 750
			if wide {
				w, h = 960, 540
			}
			if config.Width != w || config.Height != h {
				t.Fatal(config)
			}
			warm, _, err := New(nil, opts).Ranked(ctx, source.Bytes(), rank, wide)
			if err != nil || !bytes.Equal(data, warm) {
				t.Fatal("durable restart differs", err)
			}
		}
	}
	large, _, err := s.Ranked(ctx, source.Bytes(), 1, false, 744)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(large))
	if err != nil || cfg.Width != 780 || cfg.Height != 1170 {
		t.Fatalf("large rank: %dx%d, %v", cfg.Width, cfg.Height, err)
	}
	sameBucket, _, err := s.Ranked(ctx, source.Bytes(), 1, false, 760)
	if err != nil || !bytes.Equal(large, sameBucket) {
		t.Fatal("nearby sizes rendered differently", err)
	}
	if _, _, err := s.Ranked(ctx, source.Bytes(), 11, false); err == nil {
		t.Fatal("accepted rank 11")
	}
}

func TestRankedBackdrop(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 160, 90))
	for y := 0; y < 90; y++ {
		for x := 0; x < 160; x++ {
			img.SetRGBA(x, y, color.RGBA{220, 80, 40, 255})
		}
	}
	var source bytes.Buffer
	if err := png.Encode(&source, img); err != nil {
		t.Fatal(err)
	}
	s := New(nil, Options{CacheDir: t.TempDir()})
	data, _, err := s.Ranked(context.Background(), source.Bytes(), 1, true)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if got.Bounds() != image.Rect(0, 0, 960, 540) {
		t.Fatal(got.Bounds())
	}
	r, g, b, _ := got.At(850, 250).RGBA()
	if r < 40000 || g < 10000 || b < 5000 {
		t.Fatal("backdrop missing from wide card", r, g, b)
	}
	other, _, err := s.Ranked(context.Background(), source.Bytes(), 10, true)
	if err != nil || bytes.Equal(data, other) {
		t.Fatal("rank missing", err)
	}
}

func TestRankedSwellKeepsNumberInsidePoster(t *testing.T) {
	ctx := context.Background()
	var source bytes.Buffer
	poster := image.NewRGBA(image.Rect(0, 0, 64, 96))
	for y := 0; y < 96; y++ {
		for x := 0; x < 64; x++ {
			poster.SetRGBA(x, y, color.RGBA{220, 160, 100, 255})
		}
	}
	if err := png.Encode(&source, poster); err != nil {
		t.Fatal(err)
	}
	s := New(nil, Options{CacheDir: t.TempDir()})
	for _, rank := range []int{1, 10} {
		data, _, err := s.RankedPoster(ctx, source.Bytes(), rank, 240)
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if got.Bounds() != image.Rect(0, 0, 500, 750) {
			t.Fatal(got.Bounds())
		}
		// The entire top and bottom, including both left corners, stay clear.
		for _, pt := range []image.Point{{12, 12}, {250, 120}, {420, 375}, {12, 738}, {420, 650}} {
			r, g, b, _ := got.At(pt.X, pt.Y).RGBA()
			if r < 195*257 || g < 135*257 || b > 130*257 {
				t.Fatalf("rank %d altered untouched poster region at %v: rgb=(%d,%d,%d)", rank, pt, r>>8, g>>8, b>>8)
			}
		}

		// Check the source-over colors and geometry before JPEG compression.
		composite := rankedComposite(poster, rank, rankedstyle.Portrait, 500)
		width, center, inkWidth := 86, 37, 21
		if rank == 10 {
			width, center, inkWidth = 104, 48, 57
		}
		var fill image.Rectangle
		for y := 241; y < 509; y++ {
			for x := 0; x < width; x++ {
				px := composite.RGBAAt(x, y)
				if px.R >= 240 && px.G >= 232 && px.B >= 225 {
					fill = fill.Union(image.Rect(x, y, x+1, y+1))
				}
			}
		}
		if fill.Dy() < 59 || fill.Dy() > 65 || fill.Dx() < inkWidth-2 || fill.Dx() > inkWidth+2 ||
			fill.Min.X+fill.Max.X < 2*center-3 || fill.Min.X+fill.Max.X > 2*center+3 ||
			fill.Min.Y+fill.Max.Y < 747 || fill.Min.Y+fill.Max.Y > 753 {
			t.Fatalf("rank %d numeral bounds %v, want centered near (%d, 375)", rank, fill, center)
		}
		if px := composite.RGBAAt(0, 375); px.R < 63 || px.R > 71 {
			t.Fatalf("rank %d left edge tint = %v", rank, px)
		}
		if px := composite.RGBAAt(width, 375); px.R < 228 || px.R > 236 {
			t.Fatalf("rank %d curve stroke = %v", rank, px)
		}
		// At the widest point the centered stroke can cover the next two
		// columns. Compare against the resized cover beyond that band.
		cover := image.NewRGBA(composite.Bounds())
		scaleRankedCover(cover, poster)
		if px, want := composite.RGBAAt(width+2, 375), cover.RGBAAt(width+2, 375); px != want {
			t.Fatalf("rank %d changed artwork outside curve: got %v, want %v", rank, px, want)
		}
	}
}

func TestRankedSwellPreservesCoverAlphaOutsidePanel(t *testing.T) {
	const width = 1000
	poster := image.NewUniform(color.RGBA{R: 95, G: 73, B: 51, A: 128})
	cover := image.NewRGBA(image.Rect(0, 0, width, width*3/2))
	draw.Draw(cover, cover.Bounds(), poster, image.Point{}, draw.Src)
	original := cover.RGBAAt(0, 0)
	paintRankedSwell(cover, 1)

	// Include points inside the panel's bounding rectangle but clear of
	// the curve, as well as the first column beyond the stroke at midline.
	for _, pt := range []image.Point{{0, 100}, {150, 500}, {174, 750}, {150, 1000}, {0, 1400}} {
		if px := cover.RGBAAt(pt.X, pt.Y); px != original {
			t.Errorf("changed artwork outside curve at %v: got %v, want %v", pt, px, original)
		}
	}
}

func TestRankedPortraitMatchesRankedPoster(t *testing.T) {
	ctx := context.Background()
	var source bytes.Buffer
	poster := image.NewRGBA(image.Rect(0, 0, 100, 150))
	for y := 0; y < 150; y++ {
		for x := 0; x < 100; x++ {
			poster.SetRGBA(x, y, color.RGBA{230, 175, 110, 255})
		}
	}
	if err := png.Encode(&source, poster); err != nil {
		t.Fatal(err)
	}
	s := New(nil, Options{CacheDir: t.TempDir()})
	for _, rank := range []int{1, 10} {
		rankedBytes, ct, err := s.Ranked(ctx, source.Bytes(), rank, false, 500)
		if err != nil || ct != "image/jpeg" {
			t.Fatalf("Ranked(%d): ct=%s err=%v", rank, ct, err)
		}
		insetBytes, _, err := s.RankedPoster(ctx, source.Bytes(), rank, 500)
		if err != nil {
			t.Fatalf("RankedPoster(%d): %v", rank, err)
		}
		if !bytes.Equal(rankedBytes, insetBytes) {
			t.Fatalf("rank %d: Ranked(..., false) did not match unified RankedPoster", rank)
		}
		got, _, err := image.Decode(bytes.NewReader(rankedBytes))
		if err != nil {
			t.Fatal(err)
		}
		if got.Bounds() != image.Rect(0, 0, 500, 750) {
			t.Fatalf("rank %d bounds=%v, want 500x750", rank, got.Bounds())
		}
		// These areas are outside every rank treatment.
		for _, pt := range []image.Point{{250, 120}, {440, 200}} {
			r, g, b, _ := got.At(pt.X, pt.Y).RGBA()
			if r < 205*257 || g < 150*257 || b > 135*257 {
				t.Fatalf("rank %d altered artwork at %v: rgb=(%d,%d,%d)", rank, pt, r>>8, g>>8, b>>8)
			}
		}
	}
}
