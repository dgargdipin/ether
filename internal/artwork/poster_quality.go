package artwork

import (
	"bytes"
	"context"
	"image"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

// HasCatalogPosterVariants reports whether the store has a title artwork source.
func (im *Images) HasCatalogPosterVariants() bool {
	return im != nil && im.o.PosterVariants != nil
}

// ReadPluginItemArtwork reads an absolute URL from a projected plugin item.
func (im *Images) ReadPluginItemArtwork(ctx context.Context, pluginID, path string) ([]byte, string, error) {
	if im.o.PluginItemArtwork == nil {
		return nil, "", core.ErrNotAvailable
	}
	return im.o.PluginItemArtwork(ctx, pluginID, path)
}

// GetCatalogPoster upgrades undersized automatic artwork on demand. Explicit
// owner artwork and independently selected variants use their own read paths.
func (im *Images) GetCatalogPoster(ctx context.Context, title *core.Title, path, language string, width int) ([]byte, string, error) {
	ctx = WithArtworkRole(ctx, "poster")
	read := func(ctx context.Context, path string, width int) ([]byte, string, error) {
		if ValidPath(path) {
			return im.Get(ctx, path, width)
		}
		if title != nil && title.Key.IsPluginKey() && (strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://")) {
			if pluginID := title.ItemRef.Plugin(); pluginID != "" && im.o.PluginItemArtwork != nil {
				return im.ReadPluginItemArtwork(ctx, pluginID, path)
			}
		}
		if sizePath, ok := im.tmdbKeyFromURL(path); ok {
			_, filename, _ := strings.Cut(sizePath, "/")
			return im.Get(ctx, "/"+filename, width)
		}
		return im.GetUntrustedURL(ctx, path)
	}
	data, ct, err := read(ctx, path, width)
	if title == nil || path != title.PosterPath || title.IDs.TMDB <= 0 ||
		(title.Type != core.TypeMovie && title.Type != core.TypeShow) || im.o.PosterVariants == nil ||
		IsCachedArtworkOnly(ctx) || ctx.Err() != nil {
		return data, ct, err
	}

	target := min(width, 780)
	if target <= 0 {
		target = 500
	}
	if err == nil && rasterWidth(data) >= target {
		return data, ct, nil
	}

	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	variants, variantsErr := im.o.PosterVariants(bounded, title, language)
	if variantsErr == nil && variants != nil {
		var best *core.ArtworkImageFile
		for i := range variants.Posters {
			img := &variants.Posters[i]
			if !ValidPath(img.FilePath) || img.FilePath == path || img.Width < target || img.Height <= img.Width {
				continue
			}
			if best == nil || img.VoteAvg > best.VoteAvg || (img.VoteAvg == best.VoteAvg && img.Width > best.Width) {
				best = img
			}
		}
		if best != nil {
			if alt, altType, altErr := read(ctx, best.FilePath, width); altErr == nil && rasterWidth(alt) >= target {
				return alt, altType, nil
			}
		}
	}
	if err == nil {
		// Metadata or CDN failures can recover on the next view.
		kitimages.MarkNoStore(ctx)
	}
	return data, ct, err
}

func rasterWidth(data []byte) int {
	cfg, _, _ := image.DecodeConfig(bytes.NewReader(data))
	return cfg.Width
}
