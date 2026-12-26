package plex

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// FrontendArtwork is a compatibility adapter for callers already holding a Plex
// server. Shared runtime constructs artworkservice.Source directly.
type FrontendArtwork struct {
	Server          *Server
	DefaultLanguage func() string
	Variants        func(*frontend.Title, string) (*frontend.ArtworkImages, bool)
	CachedVariants  func(*frontend.Title, string) (*frontend.ArtworkImages, bool)
	Metadata        func(context.Context, frontend.ArtworkRequest, frontend.Image) frontend.Image
	VirtualSeason   func(context.Context, *frontend.User, frontend.RatingKey) (*frontend.Title, error)
	URLImages       frontend.UntrustedImageFetcher
	Raster          frontend.SVGRasterizer
}

func (a FrontendArtwork) cfg() frontend.ArtworkSourceConfig {
	if a.Server == nil {
		return frontend.ArtworkSourceConfig{}
	}
	s := a.Server
	svc := s.svc()
	stored, _ := s.catalog().(frontend.StoredTitleLookup)
	return frontend.ArtworkSourceConfig{
		Catalog:         stored,
		Collections:     s.collections(),
		Playlists:       s.playlists(),
		Visibility:      s.visibility(),
		LiveTV:          svc.liveTV,
		Discovery:       s.discovery(),
		Images:          svc.images,
		ImageURL:        svc.imageURL,
		Palettes:        svc.ultra,
		Now:             s.now,
		DefaultLanguage: a.DefaultLanguage,
		Variants:        a.Variants,
		CachedVariants:  a.CachedVariants,
		Metadata:        a.Metadata,
		PluginItem: func(ctx context.Context, v *frontend.Viewer, d frontend.Device, key frontend.RatingKey) (*frontend.Title, []frontend.Image, error) {
			t, err := s.kindItem(ctx, &Request{
				User:     v,
				ClientID: d.ID,
				Product:  d.Product,
				Platform: d.Platform,
				Language: d.Language,
			}, key)
			return t, nil, err
		},
		VirtualSeason: a.VirtualSeason,
		URLImages:     a.URLImages,
		Raster:        a.Raster,
		Generated:     svc.generatedPosters,
	}
}

func (a FrontendArtwork) source() frontend.ArtworkSource {
	if a.Server == nil {
		return nil
	}
	return frontend.NewArtworkSource(a.cfg())
}

func (a FrontendArtwork) List(ctx context.Context, req frontend.ArtworkRequest) ([]frontend.Image, bool, error) {
	src := a.source()
	if src == nil {
		return nil, false, frontend.ErrUnauthorized
	}
	return src.List(ctx, req)
}

func (a FrontendArtwork) Read(ctx context.Context, req frontend.ArtworkRequest, img frontend.Image, tr frontend.ArtworkTransform) ([]byte, string, error) {
	src := a.source()
	if src == nil {
		return nil, "", frontend.ErrUnauthorized
	}
	return src.Read(ctx, req, img, tr)
}

func (a FrontendArtwork) Warm(t frontend.Title, d frontend.Device) {
	if src := a.source() != nil; src {
		a.source().Warm(t, d)
	}
}

func (a FrontendArtwork) ChannelImage(v *frontend.Viewer, c frontend.LiveTVChannel) frontend.Image {
	src := a.source()
	if src == nil {
		return frontend.Image{}
	}
	return src.ChannelImage(v, c)
}

func (a FrontendArtwork) RemoteCache() frontend.ArtworkImageCache {
	if a.Server == nil {
		return nil
	}
	return a.Server.svc().images
}

func (a FrontendArtwork) PaletteCache() frontend.ArtworkPaletteCache {
	if a.Server == nil {
		return nil
	}
	return a.Server.ultra
}

func (a FrontendArtwork) PosterRenderer() frontend.TitlePosterRenderer {
	if a.Server == nil {
		return nil
	}
	return a.Server.generatedPosters
}

func (a FrontendArtwork) ImageURLFunc() frontend.ImageURLFunc {
	if a.Server == nil {
		return nil
	}
	return a.Server.imageURL
}

type storedPolicyKey struct{}

// withStoredPolicy tells a hub list to read the parent show from the mirror.
// A provider refresh of one series must not hold Recommended.
func withStoredPolicy(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, storedPolicyKey{}, true)
}

// Ordinary Plex routes retain their existing catalogue Get refresh behavior.
// Hub lists use the mirrored show for the playable check.
func (s *Server) artworkTitle(ctx context.Context, key frontend.RatingKey) (*frontend.Title, error) {
	if s.isExpKindKey(key) {
		return s.kindItem(ctx, FromContext(ctx), key)
	}
	if ctx != nil && ctx.Value(storedPolicyKey{}) != nil {
		if cached, ok := s.catalog().(frontend.CachedTitleReader); ok {
			return cached.CachedGet(ctx, key)
		}
	}
	return s.catalog().Get(ctx, key)
}

var _ frontend.Artwork = FrontendArtwork{}
