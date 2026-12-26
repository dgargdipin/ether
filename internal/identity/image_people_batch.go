package identity

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// IssuePersonImages signs credited portrait URLs using the same stateless HMAC
// and serve-time revalidation as single portrait grants, with one batched
// credit proof and zero persisted grant rows.
func (s *ImageGrantService) IssuePersonImages(ctx context.Context, credential string, device core.Device, targets []frontend.PersonImageTarget) ([]string, error) {
	if len(targets) > 100 {
		return nil, frontend.ErrImageBatchLimit
	}
	switch s.surface {
	case "silo", "vela", "jellyfin", "emby":
	default:
		return nil, core.ErrUnauthorized
	}
	var catalogTargets []frontend.PersonImageTarget
	var catalogPositions []int
	var pluginKeys []core.RatingKey
	pluginSeen := make(map[core.RatingKey]bool)
	for n, target := range targets {
		img := target.Image
		plugin := target.Item.IsPluginKey() && (s.surface == "jellyfin" || s.surface == "emby")
		if target.Item == 0 || (img.Kind != frontend.ImagePerson && !(plugin && img.Kind == frontend.ImagePoster)) ||
			img.Path == "" || len(img.Path) > 1024 || len(img.Tag) > 256 || len(img.Subject) > 256 {
			return nil, core.ErrUnauthorized
		}
		if plugin {
			if !pluginSeen[target.Item] {
				pluginKeys = append(pluginKeys, target.Item)
				pluginSeen[target.Item] = true
			}
			continue
		}
		catalogTargets = append(catalogTargets, target)
		catalogPositions = append(catalogPositions, n)
	}
	viewer, source, err := s.resolveCredential(ctx, credential)
	if err != nil {
		return nil, err
	}
	macKey, encBlock, err := s.grantKeys()
	if err != nil {
		return nil, core.ErrNotAvailable
	}
	allowed := make([]bool, len(targets))
	if len(catalogTargets) > 0 {
		catalogAllowed, err := s.authorizeCatalogPortraits(ctx, viewer, device, catalogTargets)
		if err != nil {
			return nil, err
		}
		for n, pos := range catalogPositions {
			allowed[pos] = catalogAllowed[n]
		}
	}
	if len(pluginKeys) > 0 {
		page, ok := s.experience().(frontend.ItemArtworkPage)
		if !ok {
			return nil, core.ErrNotAvailable
		}
		artCtx := frontend.WithoutArtworkMetadata(ctx)
		artCtx = frontend.WithArtworkKinds(artCtx, map[string]bool{frontend.ImagePerson: true, frontend.ImagePoster: true})
		listed, err := page.ItemArtworkPage(artCtx, viewer, device, pluginKeys)
		if err != nil {
			return nil, err
		}
		for n, target := range targets {
			for _, img := range listed[target.Item] {
				if frontend.SameImage(img, target.Image) {
					allowed[n] = true
					break
				}
			}
		}
	}
	secrets := make([]string, len(targets))
	sealedAny := false
	for n, target := range targets {
		if !allowed[n] {
			continue
		}
		claims := imageClaims{
			Viewer:   viewer.ID,
			Item:     int64(target.Item),
			Kind:     target.Image.Kind,
			Path:     target.Image.Path,
			Tag:      target.Image.Tag,
			Subject:  target.Image.Subject,
			Language: device.Language,
		}
		if !validateImageClaims(claims) {
			continue
		}
		secret, err := sealImageGrant(macKey, encBlock, string(s.surface), claims)
		if err != nil {
			return nil, err
		}
		secrets[n] = secret
		sealedAny = true
	}
	if sealedAny {
		if err := s.sourceStillLive(ctx, viewer.ID, source); err != nil {
			return nil, err
		}
	}
	return secrets, nil
}

func (s *ImageGrantService) authorizeCatalogPortraits(ctx context.Context, viewer *core.Viewer, device core.Device, targets []frontend.PersonImageTarget) ([]bool, error) {
	reader, ok := s.experience().(frontend.PeopleImageBatchReader)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	allowed, err := reader.AuthorizePersonImages(ctx, viewer, device, targets)
	if errors.Is(err, viewerpolicy.ErrChanged) && ctx.Err() == nil {
		allowed, err = reader.AuthorizePersonImages(ctx, viewer, device, targets)
		if errors.Is(err, viewerpolicy.ErrChanged) && ctx.Err() == nil {
			// Let the caller keep the credited names without portrait URLs.
			return make([]bool, len(targets)), nil
		}
	}
	if err != nil {
		return nil, err
	}
	if len(allowed) != len(targets) {
		return nil, core.ErrUnauthorized
	}
	return allowed, nil
}

var _ frontend.PersonImageGrantBatch = (*ImageGrantService)(nil)
