package service

import (
	"context"

	"github.com/braedonsaunders/ether/internal/artwork/selection"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

type titledBackdropLookup interface {
	TitledBackdrop(ctx context.Context, key core.RatingKey) (path, lang string)
}

func (a Source) defaultLanguage() string {
	if a.DefaultLanguage != nil {
		return a.DefaultLanguage()
	}
	return ""
}

// readWideCard resolves Wide card / Hero artwork in priority order:
//  1. Existing titled landscape art in the viewer language (TMDB language-tagged
//     backdrop or connected provider landscape thumb such as fanart.tv),
//     skipping Tier 1 when the title has an owner/manual or pinned backdrop.
//  2. Server-composited clean backdrop + clearLogo via Overlays.WideCard.
//  3. Clean typography fallback via Overlays.WideCard when no clearLogo exists.
func (a Source) readWideCard(
	ctx context.Context,
	req frontend.ArtworkRequest,
	wcBase frontend.Image,
	img frontend.Image,
	transform frontend.ArtworkTransform,
	viewerLang string,
) ([]byte, string, error) {
	sourceWidth := artworkSourceWidth(transform)
	if transform.Height > 0 && transform.Width == 0 {
		sourceWidth = max(sourceWidth, (transform.Height*16+8)/9)
	}
	fetchWidth := kitimages.PosterWidthBucket(max(960, sourceWidth))

	var title *core.Title
	if req.Item != 0 && !req.Item.IsPluginKey() && !a.isPersonalKey(req.Item) &&
		(req.Item.Kind() == core.KindMovie || req.Item.Kind() == core.KindShow) {
		authCtx := frontend.WithArtworkKinds(frontend.WithoutArtworkMetadata(ctx), map[string]bool{wcBase.Kind: true})
		entries, _, err := a.entries(authCtx, req)
		if err != nil {
			return nil, "", err
		}
		var matched *frontendArtworkEntry
		for i := range entries {
			if frontend.SameImage(entries[i].image, wcBase) {
				matched = &entries[i]
				break
			}
		}
		if matched == nil {
			return nil, "", core.ErrUnauthorized
		}
		if t, terr := a.title(ctx, req.Item); terr == nil && t != nil {
			title = t
		}
		if title != nil && !a.hasCustomBackdrop(ctx, req, *matched, title) {
			viewerLocale := selection.EffectiveLocale(viewerLang, a.defaultLanguage())
			if titledPath := a.titledLandscapePath(ctx, title, viewerLocale); titledPath != "" {
				if data, ct, rerr := a.remote(ctx, titledPath, fetchWidth); rerr == nil && len(data) > 0 && len(data) <= MaxImageBytes {
					return a.transform(ctx, img.Path, data, ct, transform)
				}
			}
		}
	}

	source := frontend.ArtworkTransform{Width: fetchWidth}
	backdropBytes, ct, err := a.Read(ctx, req, wcBase, source)
	if err != nil {
		return nil, "", err
	}
	if a.Discovery == nil || a.Discovery.Overlays == nil {
		return a.transform(ctx, img.Path, backdropBytes, ct, transform)
	}
	var logoBytes []byte
	logoCtx := frontend.WithArtworkKinds(frontend.WithoutArtworkMetadata(ctx), map[string]bool{frontend.ImageLogo: true})
	if entries, _, lerr := a.entries(logoCtx, req); lerr == nil {
		for _, entry := range entries {
			if entry.image.Kind != frontend.ImageLogo {
				continue
			}
			if lb, _, rerr := a.readEntry(logoCtx, req, entry, 500); rerr == nil && len(lb) > 0 && len(lb) <= MaxImageBytes {
				logoBytes = lb
				break
			}
		}
	}
	var titleText string
	if title != nil {
		titleText = title.Title
	} else if req.Item != 0 {
		if t, terr := a.title(ctx, req.Item); terr == nil && t != nil {
			titleText = t.Title
		}
	}
	composited, outCT, err := a.Discovery.Overlays.WideCard(ctx, backdropBytes, logoBytes, titleText, sourceWidth)
	if err != nil {
		return nil, "", err
	}
	return a.transform(ctx, img.Path, composited, outCT, transform)
}

func (a Source) hasCustomBackdrop(ctx context.Context, req frontend.ArtworkRequest, entry frontendArtworkEntry, title *core.Title) bool {
	if entry.ownerKind != "" || title.ManualArtwork&core.ManualBackdrop != 0 {
		return true
	}
	if a.Discovery != nil && experience.TitleAllowedContext(ctx, a.Visibility.Policy, req.Viewer, title) {
		selected := a.Discovery.SelectArtwork(ctx, req.Viewer, title, req.Device.Language)
		if selected.BackdropPinned {
			return true
		}
	}
	return false
}

func (a Source) titledLandscapePath(ctx context.Context, title *core.Title, viewerLocale string) string {
	if title == nil || viewerLocale == "" {
		return ""
	}
	if a.CachedVariants != nil {
		if variants, ready := a.CachedVariants(title, viewerLocale); ready && variants != nil {
			if path, _ := selection.PickTitledLandscape(viewerLocale, variants, validRemoteArtwork); path != "" {
				return path
			}
		}
	}
	if a.Variants != nil {
		if variants, ready := a.Variants(title, viewerLocale); ready && variants != nil {
			if path, _ := selection.PickTitledLandscape(viewerLocale, variants, validRemoteArtwork); path != "" {
				return path
			}
		}
	}
	if validRemoteArtwork(title.TitledBackdropPath) && selection.MatchesViewerLocale(viewerLocale, title.TitledBackdropLanguage) {
		return title.TitledBackdropPath
	}
	if lookup, ok := a.Catalog.(titledBackdropLookup); ok {
		if path, lang := lookup.TitledBackdrop(ctx, title.Key); validRemoteArtwork(path) && selection.MatchesViewerLocale(viewerLocale, lang) {
			return path
		}
	}
	return ""
}
