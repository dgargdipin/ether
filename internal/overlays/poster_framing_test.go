package overlays

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func solidPNGBytes(t *testing.T, w, h int, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type staticOverlayImages struct {
	images map[string][]byte
}

func (s staticOverlayImages) Get(_ context.Context, path string, _ int) ([]byte, string, error) {
	if b, ok := s.images[path]; ok {
		return b, "image/png", nil
	}
	return nil, "", core.ErrNotFound
}

func TestTextlessOnlyResolvesWithoutLogo(t *testing.T) {
	ctx := context.Background()
	textlessBytes := solidPNGBytes(t, 100, 150, color.NRGBA{R: 20, G: 180, B: 90, A: 255})
	origBytes := solidPNGBytes(t, 100, 150, color.NRGBA{R: 180, G: 30, B: 30, A: 255})
	images := staticOverlayImages{images: map[string][]byte{
		"/textless.png": textlessBytes,
		"/original.png": origBytes,
	}}
	svc := New(nil, Options{
		Images: images,
		Variants: func(context.Context, *core.Title, string) (Artwork, error) {
			return Artwork{
				Posters: []Variant{
					{Path: "/original.png", Language: "en"},
					{Path: "/textless.png", Language: ""},
				},
			}, nil
		},
	})
	title := &core.Title{Key: core.MovieKey(42), Type: core.TypeMovie, Title: "No Logo Film", PosterPath: "/original.png"}
	cfg := Settings{Enabled: true, ArtworkMode: ArtworkModeTextlessOnly}
	art := svc.resolveArtwork(ctx, nil, title, cfg, "en", true, artworkTargetPoster)
	if !art.PosterTextless || art.Poster != "/textless.png" {
		t.Fatalf("resolveArtwork(textless_only) = %+v, want textless /textless.png", art)
	}

	// Falls back cleanly to original when no textless variant exists.
	svcNoTextless := New(nil, Options{
		Images: images,
		Variants: func(context.Context, *core.Title, string) (Artwork, error) {
			return Artwork{Posters: []Variant{{Path: "/original.png", Language: "en"}}}, nil
		},
	})
	art = svcNoTextless.resolveArtwork(ctx, nil, title, cfg, "en", true, artworkTargetPoster)
	if art.PosterTextless || art.Poster != "/original.png" {
		t.Fatalf("resolveArtwork fallback = %+v, want /original.png", art)
	}
}

func TestShadeBandMatteSolidBaseAndFade(t *testing.T) {
	dst := image.NewRGBA(image.Rect(0, 0, 100, 200))
	for y := range 200 {
		for x := range 100 {
			dst.SetRGBA(x, y, color.RGBA{R: 200, G: 200, B: 200, A: 255})
		}
	}
	under := image.NewRGBA(dst.Bounds())
	copy(under.Pix, dst.Pix)
	band := ShadeBand{Matte: 0.20, Height: 0.30, Opacity: 1.0, Fade: "smooth"}
	paintShadeBands(dst, under, &DesignLayers{BottomShade: &band}, nil, false)

	// Inside the solid 20% bottom matte (rows 160..199): pure black.
	bottom := dst.RGBAAt(50, 195)
	if bottom.R > 2 || bottom.G > 2 || bottom.B > 2 {
		t.Fatalf("matte bottom pixel = %+v, want ~black", bottom)
	}
	// Inside the matte top edge (row 165): still pure black.
	midMatte := dst.RGBAAt(50, 165)
	if midMatte.R > 2 {
		t.Fatalf("matte mid pixel = %+v, want ~black", midMatte)
	}
	// Above the matte+fade (row 20): untouched light gray.
	top := dst.RGBAAt(50, 20)
	if top.R < 195 {
		t.Fatalf("above fade pixel = %+v, want untouched ~200", top)
	}
	// Inside the fade (row 130): strictly between black and 200.
	fade := dst.RGBAAt(50, 130)
	if fade.R <= 5 || fade.R >= 195 {
		t.Fatalf("mid fade pixel = %+v, want intermediate gray", fade)
	}
}

func TestArtFrameShiftAndBorderAndValidation(t *testing.T) {
	dst := image.NewRGBA(image.Rect(0, 0, 100, 150))
	for _, size := range []image.Point{{X: 100, Y: 150}, {X: 150, Y: 85}} {
		for _, frame := range []ArtFrame{
			{Zoom: 1, ShiftY: -.04},
			{Zoom: 1.1, ShiftX: -.50, ShiftY: .50},
			{Zoom: 1, ShiftX: .10, ShiftY: -.15},
			{Zoom: .8},
		} {
			img := image.NewRGBA(image.Rectangle{Max: size})
			for y := range size.Y {
				for x := range size.X {
					img.SetRGBA(x, y, color.RGBA{R: uint8(40 + y), G: uint8(40 + x), B: 220, A: 255})
				}
			}
			applyArtFrame(img, &frame)
			for _, p := range []image.Point{{}, {X: size.X - 1}, {Y: size.Y - 1}, size.Sub(image.Pt(1, 1))} {
				if got := img.RGBAAt(p.X, p.Y); got.A != 255 || got.B != 220 {
					t.Fatalf("%v frame %+v exposed artwork edge at %v: %+v", size, frame, p, got)
				}
			}
			if frame.ShiftY < 0 && img.RGBAAt(size.X/2, size.Y/2).R <= uint8(40+size.Y/2) {
				t.Fatalf("negative shift didn't move artwork upwards: %+v", frame)
			}
		}
	}

	border := &BorderLayer{Width: 10, Color: "#ff0000"}
	paintPosterBorder(dst, border.inset(dst.Bounds()), border.hexColor())
	if got := dst.RGBAAt(0, 0); got.R != 255 || got.G != 0 || got.B != 0 {
		t.Fatalf("border corner pixel = %+v, want red", got)
	}
	if got := dst.RGBAAt(99, 149); got.R != 255 || got.G != 0 || got.B != 0 {
		t.Fatalf("border opposite corner = %+v, want red", got)
	}

	if err := validateDesignLayers(&DesignLayers{Frame: &ArtFrame{Zoom: 3.0}}); err == nil {
		t.Fatal("expected out-of-range zoom error")
	}
	if err := validateDesignLayers(&DesignLayers{Border: &BorderLayer{Width: 50}}); err == nil {
		t.Fatal("expected out-of-range border width error")
	}
	if err := validateDesignLayers(&DesignLayers{BottomShade: &ShadeBand{Matte: 0.9, Height: 0.2, Opacity: 1}}); err == nil {
		t.Fatal("expected out-of-range matte error")
	}
}

func TestStudioBorderReservesInteriorForEdgeLayers(t *testing.T) {
	svc := New(nil, Options{})
	defer svc.Close()
	elements := PosterElements{
		StatusLabels:  []string{"NEW RELEASE"},
		QualityTokens: []string{"4K", "DV", "ATMOS"},
		RatingLabels:  []string{"8.6"},
	}
	ink := color.RGBA{R: 212, G: 34, B: 77, A: 255}
	for _, size := range []image.Point{{X: 342, Y: 513}, {X: 500, Y: 750}, {X: 960, Y: 540}} {
		for _, width := range []int{1, 8, 40} {
			for _, ribbon := range []string{RibbonShapeNotch, RibbonShapeTop, RibbonShapeBottom, RibbonShapeSash} {
				t.Run(fmt.Sprintf("%dx%d/%d/%s", size.X, size.Y, width, ribbon), func(t *testing.T) {
					dst := image.NewRGBA(image.Rectangle{Max: size})
					border := &BorderLayer{Width: width, Color: "#d4224d"}
					px := border.inset(dst.Bounds())
					inset := dst.Bounds().Inset(px)
					base := image.NewRGBA(image.Rectangle{Max: inset.Size()})
					fill := image.NewUniform(color.RGBA{R: 57, G: 74, B: 113, A: 255})
					draw.Draw(dst, dst.Bounds(), fill, image.Point{}, draw.Src)
					draw.Draw(base, base.Bounds(), fill, image.Point{}, draw.Src)
					cfg := Settings{Enabled: true, Status: true, Quality: true, Ratings: true,
						QualityStyle: QualityStyleBookmark, RatingLayout: RatingLayoutOutlined,
						Vignette: VignetteDark, RibbonShape: ribbon,
						Canvas: &CanvasDesign{Shape: "frame"}, Landscape: size.X > size.Y,
					}
					if err := svc.paintStudio(t.Context(), base, elements, nil, nil, cfg); err != nil {
						t.Fatal(err)
					}
					cfg.Layers = &DesignLayers{Border: border}
					if err := svc.paintStudio(t.Context(), dst, elements, nil, nil, cfg); err != nil {
						t.Fatal(err)
					}
					for y := range size.Y {
						for x := range size.X {
							p := image.Pt(x, y)
							want := ink
							if p.In(inset) {
								want = base.RGBAAt(x-px, y-px)
							}
							if got := dst.RGBAAt(x, y); got != want {
								t.Fatalf("pixel %v = %v, want %v", p, got, want)
							}
						}
					}

					if ribbon == RibbonShapeNotch {
						preview := &canvasPreview{landscape: cfg.Landscape}
						ctx := context.WithValue(t.Context(), canvasPreviewKey{}, preview)
						if err := svc.paintStudio(ctx, dst, elements, nil, nil, cfg); err != nil {
							t.Fatal(err)
						}
						if preview.Border == nil || preview.Border.Width != px ||
							preview.Width != inset.Dx() || preview.Height != inset.Dy() {
							t.Fatalf("preview did not reserve the same border: %+v, %dx%d", preview.Border, preview.Width, preview.Height)
						}
						for _, layer := range preview.Layers {
							if (layer.ID == "ribbon" || layer.ID == "marks") && layer.NaturalY != 0 {
								t.Fatalf("%s no longer meets the top of the interior: %v", layer.ID, layer.NaturalY)
							}
						}
					}
				})
			}
		}
	}
}

func TestLogoBoxRecolorAndAlign(t *testing.T) {
	logo := image.NewNRGBA(image.Rect(0, 0, 80, 40))
	for y := 10; y < 30; y++ {
		for x := 20; x < 60; x++ {
			logo.SetNRGBA(x, y, color.NRGBA{R: 10, G: 20, B: 200, A: 255})
		}
	}

	canvasWhite := image.NewRGBA(image.Rect(0, 0, 200, 300))
	paintLogoBoxImage(canvasWhite, logo, LogoBox{
		MaxWidth: 0.5, MaxHeight: 0.2, Bottom: 0.1, CapHeight: 0.2,
		ColorMode: "white",
	}, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	mid := canvasWhite.RGBAAt(100, 240)
	if mid.R != 255 || mid.G != 255 || mid.B != 255 || mid.A != 255 {
		t.Fatalf("white recolor center = %+v, want white", mid)
	}

	canvasLeft := image.NewRGBA(image.Rect(0, 0, 200, 300))
	paintLogoBoxImage(canvasLeft, logo, LogoBox{
		MaxWidth: 0.8, MaxHeight: 0.1, Bottom: 0.1, CapHeight: 0.2,
		ColorMode: "hex", ColorHex: "#ff0000", HAlign: "left",
	}, color.NRGBA{})
	canvasRight := image.NewRGBA(image.Rect(0, 0, 200, 300))
	paintLogoBoxImage(canvasRight, logo, LogoBox{
		MaxWidth: 0.8, MaxHeight: 0.1, Bottom: 0.1, CapHeight: 0.2,
		ColorMode: "hex", ColorHex: "#ff0000", HAlign: "right",
	}, color.NRGBA{})
	if alphaBounds(canvasLeft).Min.X >= alphaBounds(canvasRight).Min.X {
		t.Fatalf("expected left-aligned logo (%d) left of right-aligned (%d)",
			alphaBounds(canvasLeft).Min.X, alphaBounds(canvasRight).Min.X)
	}
	rPix := canvasLeft.RGBAAt(alphaBounds(canvasLeft).Min.X+5, alphaBounds(canvasLeft).Min.Y+5)
	if rPix.R != 255 || rPix.G != 0 || rPix.B != 0 {
		t.Fatalf("hex recolor pixel = %+v, want red", rPix)
	}
}

func TestStudioFramingSettingsRoundTrip(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	original := solidPNGBytes(t, 500, 750, color.NRGBA{R: 40, G: 70, B: 100, A: 255})
	textless := solidPNGBytes(t, 500, 750, color.NRGBA{R: 10, G: 150, B: 80, A: 255})
	svc := New(db, Options{Images: staticOverlayImages{images: map[string][]byte{
		"/original.png": original,
		"/textless.png": textless,
	}}})
	t.Cleanup(svc.Close)
	title := &core.Title{Key: core.MovieKey(42), Type: core.TypeMovie, PosterPath: "/original.png", LogoPath: "/logo.png"}
	if err := svc.SaveArtwork(ctx, title.Key, Artwork{
		Posters: []Variant{{Path: "/original.png", Language: "en"}, {Path: "/textless.png"}},
	}); err != nil {
		t.Fatal(err)
	}

	saved, _ := ApplyPreset(Settings{
		Canvas: &CanvasDesign{Text: "Previous design"},
		Layers: &DesignLayers{Border: &BorderLayer{Width: 20}},
	}, "logoless_clean")
	if err := svc.SaveSettings(ctx, saved); err != nil {
		t.Fatal(err)
	}
	first, ct, err := svc.PosterSized(ctx, nil, title, "en", 500)
	if err != nil || ct != "image/png" || !bytes.Equal(first, textless) {
		t.Fatalf("Logoless preset didn't serve the untouched textless image: mime=%q err=%v", ct, err)
	}
	saved.Layers = &DesignLayers{
		Frame:       &ArtFrame{Zoom: 1.05, ShiftX: 0.03},
		Border:      &BorderLayer{Width: 12, Color: "#EA0020"},
		BottomShade: &ShadeBand{Matte: .13, Height: .17, Opacity: .8},
	}
	saved.QualityStyle = QualityStyleGlassStack
	saved.RatingLayout = RatingLayoutOutlined
	if err := svc.SaveSettings(ctx, saved); err != nil {
		t.Fatal(err)
	}
	reopened := New(db, svc.o)
	t.Cleanup(reopened.Close)
	got, err := reopened.Settings(ctx)
	if err != nil || !got.Enabled || got.ArtworkMode != ArtworkModeTextlessOnly ||
		got.QualityStyle != QualityStyleGlassStack || got.RatingLayout != RatingLayoutOutlined ||
		!reflect.DeepEqual(got.Layers, normalizeDesignLayers(saved.Layers)) {
		t.Fatalf("saved Studio settings changed on read: %+v, %v", got, err)
	}
	data, _, err := reopened.PosterSized(ctx, nil, title, "en", 500)
	if err != nil {
		t.Fatal(err)
	}
	poster, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	r, g, b, _ := poster.At(4, 4).RGBA()
	if r < 0xc000 || g > 0x1800 || b > 0x4800 {
		t.Fatalf("saved border did not render: RGB %04x %04x %04x", r, g, b)
	}
}

func TestDarkMatteAndLogolessPresetsValidateAndRender(t *testing.T) {
	ctx := context.Background()
	poster := solidPNGBytes(t, 200, 300, color.NRGBA{R: 40, G: 70, B: 110, A: 255})
	logo := solidPNGBytes(t, 120, 40, color.NRGBA{R: 255, G: 200, B: 50, A: 255})
	svc := New(nil, Options{
		Images: staticOverlayImages{images: map[string][]byte{
			"/textless.png": poster,
			"/logo.png":     logo,
		}},
		Variants: func(context.Context, *core.Title, string) (Artwork, error) {
			return Artwork{Posters: []Variant{{Path: "/textless.png", Language: ""}}}, nil
		},
	})
	title := &core.Title{
		Key: core.MovieKey(99), Type: core.TypeMovie, Title: "Test Movie",
		PosterPath: "/textless.png", LogoPath: "/logo.png",
	}
	for _, id := range []string{"dark_matte", "logoless_clean", "logoless_border"} {
		cfg, ok := ApplyPreset(Settings{}, id)
		if !ok {
			t.Fatalf("missing preset %q", id)
		}
		if err := validateSettings(cfg); err != nil {
			t.Fatalf("preset %q invalid: %v", id, err)
		}
		data, ct, err := svc.PosterSized(context.WithValue(ctx, previewSettingsKey{}, cfg), nil, title, "en", 500)
		if err != nil || len(data) == 0 || ct == "" {
			t.Fatalf("preset %q render failed: len=%d ct=%q err=%v", id, len(data), ct, err)
		}
	}
}

func TestCreditsIconsValidateAndRender(t *testing.T) {
	ctx := context.Background()
	icons := []string{"film", "star", "clapper", "popcorn", "sparkles", "ticket"}
	for _, icon := range icons {
		cfg := normalizeSettings(Settings{
			Enabled: true,
			Canvas:  &CanvasDesign{CreditsIcon: icon, CreditsBackdrop: "filled"},
		})
		if err := validateSettings(cfg); err != nil {
			t.Fatalf("credits icon %q invalid: %v", icon, err)
		}
		glyph := loadCreditsGlyph(ctx, icon, 24)
		if glyph == nil || alphaBounds(toRGBA(glyph)).Empty() {
			t.Fatalf("credits icon %q failed to rasterize", icon)
		}
	}
	if err := validateSettings(normalizeSettings(Settings{Enabled: true, Canvas: &CanvasDesign{CreditsIcon: "text"}})); err != nil {
		t.Fatalf("credits icon text invalid: %v", err)
	}
}

func TestQualityIconStylesValidateAndRender(t *testing.T) {
	ctx := context.Background()
	tokens := []string{"1080P", "DV", "HDR10+", "ATMOS", "REMUX"}
	for _, tok := range tokens {
		glyph := loadQualityGlyph(ctx, tok, 20)
		if glyph == nil || alphaBounds(toRGBA(glyph)).Empty() {
			t.Fatalf("quality token %q failed to rasterize", tok)
		}
	}

	for _, tok := range []string{"4K", "DTS:X", "IMAX"} {
		if loadQualityGlyph(ctx, tok, 20) != nil {
			t.Fatalf("%s should use a plain text label", tok)
		}
	}

	svc := New(nil, Options{})
	defer svc.Close()
	styles := []string{
		QualityStyleIconRow,
		QualityStyleMediaBadges,
		QualityStyleGlassStack,
		QualityStyleMinimalIcons,
	}
	for _, style := range styles {
		cfg := normalizeSettings(Settings{
			Enabled:      true,
			Quality:      true,
			QualityStyle: style,
			Status:       true,
			RibbonShape:  RibbonShapeNotch,
		})
		if err := validateSettings(cfg); err != nil {
			t.Fatalf("quality style %q invalid: %v", style, err)
		}
		elems := PosterElements{
			QualityTokens: []string{"4K", "DV", "ATMOS"},
			StatusLabels:  []string{"NEW"},
		}
		for _, w := range []int{250, 500} {
			h := w * 3 / 2
			scale := float64(w) / 500
			plan, err := svc.planTopZone(w, h, elems, cfg, scale)
			if err != nil || plan.qualityRect.Empty() || plan.qualityRect.Overlaps(plan.ribbonRect) {
				t.Fatalf("style %q at %d px doesn't fit: quality=%v ribbon=%v err=%v", style, w, plan.qualityRect, plan.ribbonRect, err)
			}
			dst := image.NewRGBA(image.Rect(0, 0, w, h))
			if err := svc.paintStudio(ctx, dst, elems, nil, nil, cfg); err != nil || alphaBounds(dst).Empty() {
				t.Fatalf("paint %s at %d px: %v", style, w, err)
			}
		}
	}
}

func TestDolbyGlyphCentersOnLabelInk(t *testing.T) {
	s := New(nil, Options{})
	defer s.Close()
	white := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	for _, tc := range []struct {
		fontSize float64
		iconH    int
	}{{10, 12}, {14, 13}, {16, 16}} {
		face, err := s.renderFace(tc.fontSize)
		if err != nil {
			t.Fatal(err)
		}
		defer face.Close()
		for _, token := range []string{"DV", "ATMOS"} {
			const gap = 5
			w := qualityInlineWidth(face, token, tc.iconH, gap)
			dst := image.NewRGBA(image.Rect(0, 0, w, 38))
			paintQualityInline(t.Context(), dst, dst.Bounds(), face, token, tc.iconH, gap, white, white)
			glyph := alphaBounds(dst.SubImage(image.Rect(0, 0, tc.iconH, 38)).(*image.RGBA))
			word := alphaBounds(dst.SubImage(image.Rect(tc.iconH+gap, 0, w, 38)).(*image.RGBA))
			difference := glyph.Min.Y + glyph.Max.Y - word.Min.Y - word.Max.Y
			if glyph.Empty() || word.Empty() || difference < -2 || difference > 2 {
				t.Fatalf("%s at %.1fpx: glyph %v and label %v are not vertically centered", token, tc.fontSize, glyph, word)
			}
		}
	}
}

func TestOutlinedRatingPillsHonorPlacement(t *testing.T) {
	s := New(nil, Options{})
	defer s.Close()
	cfg := Settings{
		Ratings: true, RatingStyle: "combined", RatingLayout: RatingLayoutOutlined,
	}
	elements := PosterElements{RatingLabels: []string{"8.6"}}
	for _, position := range []string{"top", "bottom"} {
		cfg.Position = position
		for _, w := range []int{250, 500} {
			h := w * 3 / 2
			items, _, _, _, err := s.planStudioPillRow(w, h, elements, cfg, false, float64(w)/500)
			if err != nil || len(items) != 1 || (items[0].rect.Min.Y < h/2) != (position == "top") {
				t.Fatalf("%s placement at %dpx: %v, %v", position, w, items, err)
			}
		}
	}
}
