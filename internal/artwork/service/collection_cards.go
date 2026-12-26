package service

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type includeNetworkFallbackKey struct{}

func (a Source) collectionCardEntries(ctx context.Context, req frontend.ArtworkRequest) ([]frontendArtworkEntry, bool, error) {
	c, bound := frontend.ArtworkCollection(ctx, req.Item)
	if !bound && a.CollectionCards != nil {
		viewer := req.Viewer
		if policy, ok := a.Visibility.Policy.(core.UserPolicySource); ok {
			viewer = policy.UserPolicy(viewer)
		}
		cards, err := a.CollectionCards(ctx, viewer, []core.RatingKey{req.Item})
		if err != nil {
			return nil, false, err
		}
		c = cards[req.Item]
	}
	if c == nil || !a.Visibility.CollectionAllowed(req.Viewer, c) {
		return nil, false, core.ErrNotFound
	}
	entries := a.collectionCardImages(ctx, req, c, false)
	if ctx.Value(includeNetworkFallbackKey{}) == true && c.Key.IsHomeNetwork() && c.LogoIsWordmark {
		fallback := *c
		fallback.LogoPath, fallback.PosterPath = c.NetworkFallbackLogo, c.NetworkFallbackLogo
		fallback.LogoIsWordmark = false
		entries = append(entries, a.collectionCardImages(ctx, req, &fallback, true)...)
	}
	return entries, true, nil
}

func (a Source) collectionCardImages(ctx context.Context, req frontend.ArtworkRequest, c *core.Collection, fallback bool) []frontendArtworkEntry {
	thumb := c.PosterPath
	if a.LandscapeThumb {
		thumb = c.BackdropPath
	}
	var entries []frontendArtworkEntry
	for _, image := range []struct{ kind, path string }{
		{frontend.ImageLogo, c.LogoPath}, {frontend.ImagePoster, c.PosterPath}, {frontend.ImageThumb, thumb}, {frontend.ImageBackdrop, c.BackdropPath},
	} {
		entry := frontendArtworkEntry{remotePath: image.path}
		source := image.path
		if !fallback && artworkCollectionKey(c.Key) {
			kind := image.kind
			if kind == frontend.ImageThumb {
				kind = frontend.ImagePoster
				if a.LandscapeThumb {
					kind = frontend.ImageBackdrop
				}
			}
			if stamp := a.manualArtworkRevision(ctx, c.Key, kind).renderVersion(); stamp != "" {
				entry, source = frontendArtworkEntry{ownerKind: kind}, stamp
			}
		}
		if c.GeneratedPoster && image.kind == frontend.ImagePoster {
			entry.element, entry.remotePath = "poster", ""
			if fallback {
				entry.element = "network-fallback-poster"
			}
			source = "generated-network-poster\x00" + c.Title + "\x00" + image.path
		}
		if source == "" {
			continue
		}
		ref := artworkReference(req, image.kind, frontend.CollectionCardArtworkSubject+"\x00"+source+"\x00"+collectionStamp(c))
		entry.image = frontend.Image{Kind: image.kind, Path: ref, Tag: ref, Subject: frontend.CollectionCardArtworkSubject}
		entries = append(entries, entry)
	}
	return entries
}
