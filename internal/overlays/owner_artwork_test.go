package overlays

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
)

func TestMediUXStudioSuppressesConflictingLayers(t *testing.T) {
	ctx := t.Context()
	title := &core.Title{Key: core.EpisodeKey(1, 0, 1), Type: core.TypeEpisode, StillPath: "/still.jpg"}
	cfg := Settings{Enabled: true, Vignette: VignetteDark, Canvas: &CanvasDesign{Objects: map[string]ObjectPlacement{"ratings": {Locked: true}}}}
	s := New(nil, Options{SkipTitleLayers: func(_ context.Context, key *core.Title, kind string) bool {
		return key.Key == title.Key && kind == "still"
	}})
	defer s.Close()
	report := s.inspectWithAspect(ctx, nil, title, cfg, "", true)
	skipped := map[string]string{}
	for _, layer := range report.Layers {
		if layer.State == "skipped" {
			skipped[layer.Key] = layer.Reason
		}
	}
	if len(skipped) != 2 || skipped["logo"] != "custom_artwork" || skipped["vignette"] != "custom_artwork" {
		t.Fatalf("skipped layers = %v", skipped)
	}
	output := withoutTitleLayers(cfg)
	if !output.Canvas.isHidden("logo") || !output.Canvas.isHidden("vignette") || output.Canvas.isHidden("ratings") ||
		!output.Canvas.Objects["ratings"].Locked || cfg.Canvas.isHidden("logo") || cfg.Vignette != VignetteDark {
		t.Fatalf("layer changes leaked into the saved design: %+v", output.Canvas)
	}
}

type studioCreditPosterSource struct {
	studioFakeImages
	winner artwork.PosterImage
}

func (s *studioCreditPosterSource) GetPosterForStudio(context.Context, *core.Title, string, string, int, func(context.Context) string) (artwork.PosterImage, error) {
	return s.winner, nil
}

func TestStudioCanvasCreditsOnlyResolvedMediuxArtwork(t *testing.T) {
	original := makeTestPosterJPEG(t, 50, 75, color.RGBA{R: 40, G: 75, B: 90, A: 255})
	title := core.Title{Key: core.MovieKey(101), Type: core.TypeMovie}
	source := &studioCreditPosterSource{}
	calls := 0
	s := New(nil, Options{
		Images: source,
		MediuxAttribution: func(_ context.Context, got *core.Title, kind string, data []byte) *artwork.MediuxAttribution {
			calls++
			if got.Key != title.Key || kind != "poster" || !bytes.Equal(data, original) {
				t.Fatalf("credit resolution got the wrong source: key=%s kind=%q", got.Key, kind)
			}
			return &artwork.MediuxAttribution{CreatorUsername: "Artwork Creator"}
		},
	})
	defer s.Close()
	r := s.Router(previewCatalog{title: title}, nil)
	settings := "?settings=" + url.QueryEscape(`{"enabled":false}`)
	for _, tc := range []struct {
		name       string
		route      string
		source     string
		withCredit bool
	}{
		{name: "owner artwork", route: "/canvas/", source: "owner", withCredit: true},
		{name: "earlier provider wins", route: "/canvas/", source: "tmdb"},
		{name: "ordinary image preview", route: "/preview/", source: "owner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = 0
			source.winner = artwork.PosterImage{Data: original, ContentType: "image/jpeg", Source: tc.source}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.route+title.Key.String()+settings, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("preview failed: %d %s", w.Code, w.Body.String())
			}
			if tc.route == "/canvas/" {
				var canvas canvasPreview
				if err := json.Unmarshal(w.Body.Bytes(), &canvas); err != nil {
					t.Fatal(err)
				}
				if tc.withCredit != (canvas.MediuxAttribution != nil) || canvas.Base == "" {
					t.Fatalf("unexpected canvas: credit=%+v base=%t", canvas.MediuxAttribution, canvas.Base != "")
				}
			}
			if tc.withCredit && calls != 1 || !tc.withCredit && calls != 0 {
				t.Fatalf("resolved artwork credit checked %d times", calls)
			}
		})
	}
}

func TestStudioLandscapeContainsVerifiedMediuxArtwork(t *testing.T) {
	s := New(nil, Options{})
	defer s.Close()
	art := image.NewRGBA(image.Rect(0, 0, 120, 240))
	red, green, blue := color.RGBA{R: 255, A: 255}, color.RGBA{G: 255, A: 255}, color.RGBA{B: 255, A: 255}
	draw.Draw(art, image.Rect(0, 0, 120, 50), image.NewUniform(red), image.Point{}, draw.Src)
	draw.Draw(art, image.Rect(0, 50, 120, 190), image.NewUniform(green), image.Point{}, draw.Src)
	draw.Draw(art, image.Rect(0, 190, 120, 240), image.NewUniform(blue), image.Point{}, draw.Src)
	var data bytes.Buffer
	if err := png.Encode(&data, art); err != nil {
		t.Fatal(err)
	}
	cfg := Settings{
		landscapeTarget: true,
		Canvas:          &CanvasDesign{LandscapeLook: &landscapelook.Settings{Shade: "off"}},
	}
	tests := []struct {
		name        string
		credit      *artwork.MediuxAttribution
		top, bottom color.RGBA
		borderWidth int
	}{
		{name: "verified MediUX keeps its edges even without a creator name",
			credit: &artwork.MediuxAttribution{Revision: "active"}, top: red, bottom: blue},
		{name: "MediUX and border preserve the same edges", borderWidth: 40,
			credit: &artwork.MediuxAttribution{Revision: "active"}, top: red, bottom: blue},
		{name: "ordinary source preserves the center crop", top: green, bottom: green},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			canvas := &canvasPreview{landscape: true, MediuxAttribution: tc.credit}
			ctx := context.WithValue(t.Context(), canvasPreviewKey{}, canvas)
			cfg := cfg
			inset := 0
			if tc.borderWidth != 0 {
				border := &BorderLayer{Width: tc.borderWidth, Color: "#ffffff"}
				cfg.Layers = &DesignLayers{Border: border}
				inset = border.inset(image.Rect(0, 0, 120, 68))
			}
			if _, err := s.renderStudioPoster(ctx, data.Bytes(), PosterElements{}, nil, nil, cfg, 640); err != nil {
				t.Fatal(err)
			}
			if canvas.Width != 120-2*inset || canvas.Height != 68-2*inset {
				t.Fatalf("landscape frame is %dx%d", canvas.Width, canvas.Height)
			}
			_, encoded, ok := strings.Cut(canvas.Base, ",")
			if !ok {
				t.Fatal("missing preview data")
			}
			frame, err := png.Decode(base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded)))
			if err != nil {
				t.Fatal(err)
			}
			x := canvas.Width / 2
			for y, want := range map[int]color.RGBA{2: tc.top, canvas.Height - 3: tc.bottom} {
				if got := color.RGBAModel.Convert(frame.At(x, y)); got != want {
					t.Fatalf("preview pixel at row %d = %v, want %v", y, got, want)
				}
			}
		})
	}
}

func TestStudioImportedTitleFallback(t *testing.T) {
	title := &core.Title{Type: core.TypeMovie, Title: "An unlettered poster"}
	cfg := Settings{
		ArtworkMode:  ArtworkModeTextless,
		Vignette:     VignetteDark,
		RatingLayout: RatingLayoutFrostedBar,
		Layers: &DesignLayers{
			Font:        "oswald",
			Logo:        &LogoBox{MaxWidth: .8, MaxHeight: .3},
			BottomShade: &ShadeBand{Height: .5, Opacity: 1},
			Info:        &InfoLine{Kind: "bar", Plate: &BarPlate{Height: .08}},
		},
	}
	treated, label := studioTitleTreatment(cfg, title, true, false)
	if label != title.Title || treated.Layers.BottomShade == nil {
		t.Fatalf("textless treatment = %q, %+v", label, treated.Layers)
	}
	sprite, err := renderTitleText(label, defaultTitleTextStyle(), image.Rect(0, 0, 500, 750))
	if err != nil || sprite == nil || alphaBounds(toRGBA(sprite)).Empty() {
		t.Fatalf("missing title lettering: %v", err)
	}
	original, label := studioTitleTreatment(cfg, title, false, false)
	if label != "" || original.Layers.BottomShade != nil || original.Layers.Info.Kind != "clean" ||
		original.Layers.Info.Plate != nil || cfg.Layers.BottomShade == nil || cfg.Layers.Info.Plate == nil {
		t.Fatalf("original artwork treatment = %q, %+v", label, original.Layers)
	}
	cfg.Layers.ShadeOnOriginal = true
	original, _ = studioTitleTreatment(cfg, title, false, false)
	if original.Layers.BottomShade == nil || original.Vignette != VignetteDark || original.Layers.Info.Plate != nil {
		t.Fatalf("original shade opt-in = %+v", original.Layers)
	}
}

func TestStudioTitleTextLaysOutShortLongAndJapaneseTitles(t *testing.T) {
	bounds := image.Rect(0, 0, 500, 750)
	style := defaultTitleTextStyle()
	for _, title := range []string{
		"Tears of Steel",
		"After the Last Signal: Across the City at the End of the World",
		"鋼鉄の涙 夜明けの街",
	} {
		t.Run(title, func(t *testing.T) {
			layer, err := renderTitleText(title, style, bounds)
			if err != nil {
				t.Fatal(err)
			}
			ink := alphaBounds(layer)
			if ink.Empty() || !ink.In(image.Rect(58, 305, 446, 545)) {
				t.Fatalf("title ink falls outside the title box: %v", ink)
			}
			if title == "Tears of Steel" && (ink.Dy() < 158 || ink.Dy() > 174 || ink.Dx() < 291 || ink.Dx() > 312) {
				t.Fatalf("expected the measured two-line title treatment, got %v", ink)
			}
			if title[0] == 'A' && (ink.Min.Y+ink.Max.Y < 894 || ink.Min.Y+ink.Max.Y > 922) {
				t.Fatalf("long title did not stay centred in the title area: %v", ink)
			}
		})
	}
}

func TestStudioOriginalDetailsStayAboveCredits(t *testing.T) {
	title := &core.Title{Type: core.TypeMovie, Title: "Tears of Steel"}
	cfg := Settings{
		ArtworkMode: ArtworkModeTextless,
		Layers: &DesignLayers{
			Font: "inter",
			Logo: &LogoBox{},
			Info: &InfoLine{Kind: "bar", Fields: []string{"genre", "rating"}, Size: .066, Plate: &BarPlate{Height: .08}},
		},
	}
	cfg, _ = studioTitleTreatment(cfg, title, false, false)
	s := New(nil, Options{})
	defer s.Close()
	layer := image.NewRGBA(image.Rect(0, 0, 500, 750))
	if err := s.paintInfoLine(layer, cfg.Layers, "Science Fiction", 2012, 86); err != nil {
		t.Fatal(err)
	}
	ink := alphaBounds(layer)
	if ink.Empty() || !ink.In(image.Rect(75, 594, 425, 635)) {
		t.Fatalf("compact details crossed the frame or its credit area: %v", ink)
	}
}
