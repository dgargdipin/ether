package selection

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEffectiveLocale(t *testing.T) {
	if got := EffectiveLocale("fr-CA", "en-US"); got != "fr-CA" {
		t.Fatalf("EffectiveLocale(fr-CA, en-US) = %q, want fr-CA", got)
	}
	if got := EffectiveLocale("", "de-DE"); got != "de-DE" {
		t.Fatalf("EffectiveLocale('', de-DE) = %q, want de-DE", got)
	}
	if got := EffectiveLocale("", ""); got != "en" {
		t.Fatalf("EffectiveLocale('', '') = %q, want en", got)
	}
	if got := EffectiveLocale("invalid---tag", "es"); got != "es" {
		t.Fatalf("EffectiveLocale(invalid, es) = %q, want es", got)
	}
}

func TestMatchesViewerLocale(t *testing.T) {
	if !MatchesViewerLocale("en-US", "en") {
		t.Fatal("expected en-US to match en")
	}
	if !MatchesViewerLocale("fr-CA", "fr") {
		t.Fatal("expected fr-CA to match fr")
	}
	if MatchesViewerLocale("en-US", "") {
		t.Fatal("textless candidate must not match as titled")
	}
	if MatchesViewerLocale("en-US", "fr") {
		t.Fatal("en-US must not match fr")
	}
	if MatchesViewerLocale("en-US", "xx") {
		t.Fatal("en-US must not match xx (No Language)")
	}
	if MatchesViewerLocale("zh-Hans-CN", "zh-Hant-TW") {
		t.Fatal("simplified and traditional Chinese scripts must not match")
	}
}

func TestPickTitledLandscape(t *testing.T) {
	t.Run("picks viewer-language TMDB backdrop and ignores textless", func(t *testing.T) {
		images := &core.ArtworkImages{
			Backdrops: []core.ArtworkImageFile{
				{FilePath: "/textless.jpg", Width: 3840, Height: 2160, ISO639: "", VoteAvg: 9.0},
				{FilePath: "/french.jpg", Width: 1920, Height: 1080, ISO639: "fr", VoteAvg: 8.0},
				{FilePath: "/en-low.jpg", Width: 1280, Height: 720, ISO639: "en", VoteAvg: 5.0},
				{FilePath: "/en-high.jpg", Width: 1920, Height: 1080, ISO639: "en", VoteAvg: 6.5},
				{FilePath: "/en-portrait.jpg", Width: 1000, Height: 1500, ISO639: "en", VoteAvg: 9.9},
			},
		}
		path, lang := PickTitledLandscape("en-US", images, core.ValidArtworkPath)
		if path != "/en-high.jpg" || lang != "en" {
			t.Fatalf("got (%q, %q), want (/en-high.jpg, en)", path, lang)
		}
	})

	t.Run("returns empty when only textless or wrong-language backdrops exist", func(t *testing.T) {
		images := &core.ArtworkImages{
			Backdrops: []core.ArtworkImageFile{
				{FilePath: "/textless.jpg", Width: 1920, Height: 1080, ISO639: "", VoteAvg: 8.0},
				{FilePath: "/ja.jpg", Width: 1920, Height: 1080, ISO639: "ja", VoteAvg: 7.0},
			},
		}
		path, lang := PickTitledLandscape("en-US", images, core.ValidArtworkPath)
		if path != "" || lang != "" {
			t.Fatalf("got (%q, %q), want empty", path, lang)
		}
	})

	t.Run("picks provider landscape thumb matching viewer language", func(t *testing.T) {
		images := &core.ArtworkImages{
			Backdrops: []core.ArtworkImageFile{
				{FilePath: "/textless.jpg", Width: 1920, Height: 1080, ISO639: "", VoteAvg: 8.0},
			},
			Thumbs: []core.ArtworkImageFile{
				{FilePath: "https://assets.fanart.tv/fanart/movies/1/moviethumb/fr.jpg", Width: 1000, Height: 562, ISO639: "fr", VoteAvg: 5},
				{FilePath: "https://assets.fanart.tv/fanart/movies/1/moviethumb/en.jpg", Width: 1000, Height: 562, ISO639: "en", VoteAvg: 4},
			},
		}
		path, lang := PickTitledLandscape("en-US", images, nil)
		if path != "https://assets.fanart.tv/fanart/movies/1/moviethumb/en.jpg" || lang != "en" {
			t.Fatalf("got (%q, %q), want fanart en thumb", path, lang)
		}
	})

	t.Run("prefers viewer-language backdrop over untagged provider thumb", func(t *testing.T) {
		images := &core.ArtworkImages{
			Backdrops: []core.ArtworkImageFile{
				{FilePath: "/en-titled.jpg", Width: 1920, Height: 1080, ISO639: "en", VoteAvg: 4.0},
			},
			Thumbs: []core.ArtworkImageFile{
				{FilePath: "https://assets.fanart.tv/fanart/movies/1/moviethumb/universal.jpg", Width: 1000, Height: 562, ISO639: "", VoteAvg: 9.0},
			},
		}
		path, lang := PickTitledLandscape("en-US", images, nil)
		if path != "/en-titled.jpg" || lang != "en" {
			t.Fatalf("got (%q, %q), want /en-titled.jpg", path, lang)
		}
	})

	t.Run("accepts untagged provider thumb when no language-tagged candidate exists", func(t *testing.T) {
		images := &core.ArtworkImages{
			Thumbs: []core.ArtworkImageFile{
				{FilePath: "https://assets.fanart.tv/fanart/movies/1/moviethumb/universal.jpg", Width: 1000, Height: 562, ISO639: ""},
			},
		}
		path, lang := PickTitledLandscape("fr-FR", images, nil)
		if path != "https://assets.fanart.tv/fanart/movies/1/moviethumb/universal.jpg" || lang != "" {
			t.Fatalf("got (%q, %q), want universal thumb", path, lang)
		}
	})
}
