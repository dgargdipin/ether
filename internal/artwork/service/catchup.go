package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// CatchUpPosterImage describes a portrait even when the guide supplied no icon.
// It is safe to construct while browsing because it does not fetch artwork.
func CatchUpPosterImage(viewer *core.Viewer, channel, programme string) frontend.Image {
	req := frontend.ArtworkRequest{Viewer: viewer}
	ref := artworkReference(req, frontend.ImagePoster, "catchup-poster-v1\x00"+channel+"\x00"+programme)
	return frontend.Image{Kind: frontend.ImagePoster, Path: ref, Tag: ref, Subject: programme}
}

func (a Source) catchUpPosterEntries(ctx context.Context, req frontend.ArtworkRequest) ([]frontendArtworkEntry, bool, error) {
	source, ok := a.LiveTV.(interface {
		CatchUpAiringForArtwork(context.Context, *core.User, string) (livetv.Programme, error)
	})
	if !ok {
		return nil, false, core.ErrNotAvailable
	}
	p, err := source.CatchUpAiringForArtwork(ctx, req.Viewer, frontend.CatchUpEpisodeID(req.Programme))
	if err != nil {
		return nil, false, err
	}
	if p.ChannelID != req.Channel {
		return nil, false, core.ErrNotFound
	}
	image := CatchUpPosterImage(req.Viewer, p.ChannelID, p.ID)
	return []frontendArtworkEntry{{image: image, programme: &p}}, true, nil
}

func (a Source) readCatchUpPoster(ctx context.Context, req frontend.ArtworkRequest, p livetv.Programme) ([]byte, string, error) {
	portrait := func(path string) ([]byte, string, error) {
		if _, _, titleArt := livetv.ParseArtworkRef(path); !titleArt && !validRemoteArtwork(path) {
			return nil, "", core.ErrNotFound
		}
		data, ct, err := a.readEntry(ctx, frontend.ArtworkRequest{Viewer: req.Viewer, Device: req.Device},
			frontendArtworkEntry{programme: &p, programmePath: path}, 500)
		if err != nil || len(data) == 0 || len(data) > MaxImageBytes {
			return nil, "", core.ErrNotAvailable
		}
		render := func(context.Context) ([]byte, string, error) { return artwork.CatchUpPortrait(data) }
		if cache, ok := a.Images.(kitimages.VariantCache); ok {
			return cache.Variant(ctx, data, ct, "catchup-portrait-v1", render)
		}
		return render(ctx)
	}

	if data, ct, err := portrait(p.Item.Thumb); err == nil {
		return data, ct, nil
	}
	for _, key := range []core.RatingKey{p.Item.ShowKey, p.Item.Key} {
		if key == 0 {
			continue
		}
		if t, err := a.title(ctx, key); err == nil && a.visible(ctx, req.Viewer, t) && t.PosterPath != "" {
			if data, ct, err := portrait(livetv.ArtworkRef(key, t.PosterPath, "poster")); err == nil {
				return data, ct, nil
			}
		}
	}
	if a.GuideArtwork != nil && ctx.Err() == nil {
		title, kind := p.Item.Title, core.MediaType("")
		switch p.Item.MediaType {
		case "movie":
			kind = core.TypeMovie
		case "show", "episode":
			kind = core.TypeShow
			if p.Item.ShowTitle != "" {
				title = p.Item.ShowTitle
			}
		}
		path, _, err := a.GuideArtwork(ctx, title, p.Item.Year, kind)
		if err == nil && path != p.Item.Thumb && artwork.ValidPath(path) {
			if data, ct, err := portrait(path); err == nil {
				return data, ct, nil
			}
		}
	}
	if p.Item.Art != p.Item.Thumb {
		if data, ct, err := portrait(p.Item.Art); err == nil {
			return data, ct, nil
		}
	}
	return a.generatedCatchUpPoster(ctx, req, p)
}

func (a Source) generatedCatchUpPoster(ctx context.Context, req frontend.ArtworkRequest, p livetv.Programme) ([]byte, string, error) {
	if a.Generated == nil {
		return nil, "", core.ErrNotAvailable
	}
	channel, _ := a.oneChannel(ctx, req.Viewer, p.ChannelID)
	title := artwork.TitlePoster{Key: p.ChannelID, Title: p.Item.Title, Subtitle: channel.Name, Width: 500}
	poster, ct, err := a.Generated.Title(ctx, title)
	if err != nil {
		return nil, "", err
	}
	logo, logoType, err := a.readChannelLogo(ctx, channel)
	if err != nil || len(logo) == 0 || len(logo) > MaxImageBytes {
		return poster, ct, nil
	}
	if strings.HasPrefix(logoType, "image/svg+xml") && a.Raster != nil {
		logo, _, err = a.Raster.Rasterize(ctx, "", logo, artwork.RasterOptions{Width: 300, Format: "png"})
		if err != nil {
			return poster, ct, nil
		}
	}
	render := func(context.Context) ([]byte, string, error) { return artwork.CatchUpPosterWithLogo(poster, logo) }
	if cache, ok := a.Images.(kitimages.VariantCache); ok {
		key := fmt.Sprintf("catchup-logo-v1/%x", kitimages.SumFor(ctx, logo))
		if data, contentType, err := cache.Variant(ctx, poster, ct, key, render); err == nil {
			return data, contentType, nil
		}
	} else if data, contentType, err := render(ctx); err == nil {
		return data, contentType, nil
	}
	return poster, ct, nil
}
