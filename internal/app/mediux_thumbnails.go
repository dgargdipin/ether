package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediux"
)

const mediuxThumbnailGrantScope = "mediux-gallery-rendition-v1"

type mediuxThumbnailGrant struct {
	Owner int64
	Ref   mediux.Ref
	Kind  mediux.AssetKind
	ArtID string
	Until int64
}

func mediuxThumbnailURL(ref mediux.Ref, kind mediux.AssetKind) string {
	return fmt.Sprintf("%s/thumbnails/%s/%d?kind=%s", mediuxAdminBase, ref.Kind, ref.ID, kind)
}

func (m *ownerMediUX) representative(ctx context.Context, ref mediux.Ref, kind mediux.AssetKind) (mediux.Asset, []mediux.Asset, error) {
	switch kind {
	case "", mediux.Poster, mediux.Backdrop, mediux.SeasonPoster, mediux.TitleCard:
	default:
		return mediux.Asset{}, nil, mediux.ErrInput
	}
	set, err := m.client.Set(ctx, ref)
	if err != nil {
		return mediux.Asset{}, nil, err
	}
	assets := mediuxAssets(set)
	for _, asset := range assets {
		if kind == "" || mediuxRepresentativeKind(asset.Kind) == kind {
			return asset, assets, nil
		}
	}
	return mediux.Asset{}, nil, core.ErrNotFound
}

func (m *ownerMediUX) Thumbnail(ctx context.Context, ref mediux.Ref, kind mediux.AssetKind) ([]byte, string, error) {
	asset, _, err := m.representative(ctx, ref, kind)
	if err != nil {
		return nil, "", err
	}
	return m.fetchMediuxThumbnail(ctx, asset.Art)
}

func (m *ownerMediUX) DescribeThumbnail(ctx context.Context, owner int64, ref mediux.Ref, kind mediux.AssetKind) (admin.MediUXThumbnail, error) {
	asset, assets, err := m.representative(ctx, ref, kind)
	if err != nil {
		return admin.MediUXThumbnail{}, err
	}
	if _, err := asset.Art.PlaceholderURL(); err != nil {
		return admin.MediUXThumbnail{}, err
	}
	grant := mediuxThumbnailGrant{Owner: owner, Ref: ref, Kind: kind, ArtID: asset.Art.ID, Until: time.Now().Add(20 * time.Minute).Unix()}
	payload, err := json.Marshal(grant)
	if err != nil {
		return admin.MediUXThumbnail{}, err
	}
	token, err := m.app.cfg.Seal(mediuxThumbnailGrantScope, payload)
	if err != nil {
		return admin.MediUXThumbnail{}, err
	}
	imageURL := mediuxThumbnailURL(ref, kind) + "&rendition=" + url.QueryEscape(token)
	counts := make(map[string]int)
	for _, asset := range assets {
		counts[mediuxAssetCountKey(asset.Kind)]++
	}
	thumb := admin.MediUXThumbnail{
		ImageURL: imageURL, PlaceholderURL: imageURL + "&size=placeholder",
		ArtworkID: asset.Art.ID, Counts: counts,
	}
	if asset.Creator != nil {
		thumb.CreatorUsername = asset.Creator.Username
	}
	return thumb, nil
}

func (m *ownerMediUX) ThumbnailRendition(ctx context.Context, owner int64, ref mediux.Ref, kind mediux.AssetKind, token, size string) ([]byte, string, error) {
	if len(token) > 2048 || size != "" && size != "placeholder" {
		return nil, "", mediux.ErrInput
	}
	var grant mediuxThumbnailGrant
	payload, err := m.app.cfg.Unseal(mediuxThumbnailGrantScope, token)
	if err != nil || json.Unmarshal(payload, &grant) != nil || grant.Owner != owner || grant.Ref != ref || grant.Kind != kind ||
		time.Now().Unix() >= grant.Until {
		return nil, "", core.ErrNotFound
	}
	art := mediux.Art{ID: grant.ArtID}
	if size == "placeholder" {
		return m.fetchMediuxPlaceholder(ctx, art)
	}
	return m.fetchMediuxThumbnail(ctx, art)
}

func (m *ownerMediUX) fetchMediuxPlaceholder(ctx context.Context, art mediux.Art) ([]byte, string, error) {
	src, err := art.PlaceholderURL()
	if err != nil {
		return nil, "", err
	}
	return m.fetchMediuxURL(ctx, src)
}
