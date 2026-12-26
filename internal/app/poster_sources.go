package app

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

func (a *App) posterSources(ctx context.Context) overlays.PosterSources {
	p := a.cfg.Read().Posters.Normalize()
	out := overlays.PosterSources{Order: p.EffectiveOrder()}
	add := func(id, label, search string, configured bool) {
		out.Sources = append(out.Sources, overlays.PosterSource{
			ID: id, Label: label, Configured: configured,
			Setup: "/services/overview?search=" + url.QueryEscape(search),
		})
	}
	for _, source := range a.catalog.MetadataSources().All() {
		if source.Capabilities().Images {
			label, search := posterSourceLabel(source)
			add(string(source.ID()), label, search, source.Configured())
		}
	}
	ownerConfigured := p.AssetFolder != ""
	if !ownerConfigured && a.artwork != nil {
		count, _, _, _ := a.artwork.OwnerLocalStatus()
		ownerConfigured = count > 0
	}
	if !ownerConfigured && a.catalog != nil {
		ownerConfigured, _ = a.catalog.HasManualArtwork(ctx, frontend.ImagePoster)
	}
	add("owner", "Your posters", "PosterFlow", ownerConfigured && (p.OwnerEnabled == nil || *p.OwnerEnabled))
	accounts := p.Accounts.Entries()
	for _, provider := range []struct{ id, name string }{
		{"postersplus", "PostersPlus"}, {"xrdb", "XRDB"}, {"betterposters", "BetterPosters"},
		{"rpdb", "RPDB"}, {"custom", "Custom posters"},
	} {
		add(provider.id, provider.name, provider.name, accounts[provider.id].Enabled)
	}
	return out
}

func posterSourceLabel(source core.MetadataSource) (string, string) {
	switch source.ID() {
	case core.MetadataTMDB:
		return "TMDB", "TMDB"
	case core.MetadataTVDB:
		return "TVDB", "TheTVDB"
	case core.MetadataFanart:
		return "Fanart.tv", "Fanart.tv"
	default:
		name := core.MetadataSourceName(source)
		return name, name
	}
}

func (a *App) studioOwnerArtworkVersion(ctx context.Context, t *core.Title, kind string) string {
	if a.artwork == nil {
		return ""
	}
	if kind == frontend.ImagePoster && (t.Key.Kind() == core.KindMovie || t.Key.Kind() == core.KindShow) &&
		!slices.Contains(a.cfg.Read().Posters.EffectiveOrder(), "owner") {
		return ""
	}
	return a.artwork.OwnerArtworkVersionContext(ctx, t, kind)
}

func (a *App) readRegisteredPoster(ctx context.Context, id string, t *core.Title, fallback string, width int) ([]byte, string, error) {
	if id == "owner" {
		if a.artwork == nil {
			return nil, "", core.ErrNotAvailable
		}
		return a.artwork.ReadTitleOwnerArtwork(ctx, t, frontend.ImagePoster)
	}
	if id == string(core.MetadataTMDB) && artwork.ValidPath(fallback) {
		return a.images.GetCatalogPoster(ctx, t, fallback, "", width)
	}
	source := a.catalog.MetadataSources().Get(core.MetadataSourceID(id))
	if source == nil || !source.Configured() || !source.Capabilities().Images {
		return nil, "", core.ErrNotAvailable
	}
	if artwork.IsCachedArtworkOnly(ctx) {
		return nil, "", core.ErrNotAvailable
	}
	fanart := id == string(core.MetadataFanart)
	if fanart {
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		ctx = bounded
	}
	ref, err := a.catalog.TitleSourceRef(ctx, t, source)
	if err != nil {
		return nil, "", err
	}
	images, err := source.Images(ctx, ref)
	if err != nil {
		if fanart && !errors.Is(err, core.ErrNotFound) {
			kitimages.MarkNoStore(ctx)
		}
		return nil, "", err
	}
	retry := false
	for _, poster := range images.Posters {
		data, contentType, err := a.readRegisteredPosterImage(ctx, id, poster.FilePath, width)
		if err == nil {
			return data, contentType, nil
		}
		retry = retry || !errors.Is(err, artwork.ErrNotFound)
	}
	if fanart && retry {
		kitimages.MarkNoStore(ctx)
	}
	return nil, "", core.ErrNotFound
}

func (a *App) readRegisteredPosterImage(ctx context.Context, id, path string, width int) ([]byte, string, error) {
	if pluginID, ok := strings.CutPrefix(id, adapters.PluginMetadataSourcePrefix); ok && !artwork.ValidPath(path) {
		return a.readPluginArtworkForPlugin(ctx, pluginID, path)
	}
	return a.images.GetCatalogPoster(ctx, nil, path, "", width)
}

func (a *App) generatedPosterFallback(ctx context.Context, t *core.Title, width int) ([]byte, string, error) {
	if p, ok := artwork.ForTitle(t); ok {
		p.Width = width
		return a.titlePosters().Title(ctx, p)
	}
	return nil, "", core.ErrNotFound
}

func (a *App) explicitPosterRatings(ctx context.Context) []string {
	if a.overlays != nil {
		if settings, err := a.overlays.Settings(ctx); err == nil && settings.Enabled && settings.Ratings {
			return settings.RatingSources
		}
	}
	return nil
}

func (a *App) studioOwnerArtwork(ctx context.Context, t *core.Title, kind string) ([]byte, string, error) {
	if a.artwork == nil {
		return nil, "", core.ErrNotFound
	}
	return a.artwork.ReadTitleOwnerArtwork(ctx, t, kind)
}

func (a *App) studioMediuxAttribution(ctx context.Context, t *core.Title, kind string, data []byte) *artwork.MediuxAttribution {
	if a.artwork == nil {
		return nil
	}
	return a.artwork.MediuxAttribution(ctx, t, kind, data)
}

func (a *App) studioSkipTitleLayers(ctx context.Context, t *core.Title, kind string) bool {
	if a.artwork == nil || t.ManualArtwork&studioArtworkBit(kind) == 0 && t.Key.Kind() != core.KindCollection && t.Key.Kind() != core.KindSmart {
		return false
	}
	titled, skip := a.artwork.MediUXOverlayPolicy(ctx, t.Key, kind)
	return titled && skip
}

func studioArtworkBit(kind string) int {
	switch kind {
	case frontend.ImagePoster:
		return core.ManualPoster
	case frontend.ImageBackdrop:
		return core.ManualBackdrop
	case frontend.ImageStill:
		return core.ManualStill
	default:
		return 0
	}
}

func (a *App) studioCollectionSubject(ctx context.Context, u *core.User, key core.RatingKey) (*core.Title, error) {
	if a.collections == nil || u == nil {
		return nil, core.ErrNotFound
	}
	c, err := a.collections.Get(ctx, u, key)
	if err != nil {
		return nil, err
	}
	return &core.Title{Key: key, Type: c.Type, Title: c.Title, PosterPath: c.PosterPath, BackdropPath: c.BackdropPath, LogoPath: c.LogoPath}, nil
}
