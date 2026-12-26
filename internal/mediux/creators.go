package mediux

import (
	"context"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

func copyAssetDetails(assets []Asset, source Set) {
	byID := make(map[string]Asset)
	add := func(assets []Asset) {
		for _, asset := range assets {
			byID[asset.Art.ID] = asset
		}
	}
	add(source.Assets)
	for _, child := range source.Members {
		add(child.Assets)
	}
	for i := range assets {
		target := &assets[i]
		if matched, ok := byID[target.Art.ID]; ok {
			if matched.Creator != nil {
				target.Creator = matched.Creator
			}
			if target.Art.JPEG {
				target.Art.OriginalExtension = matched.Art.OriginalFormat()
			}
		}
	}
}

func needsAssetDetails(asset Asset) bool {
	return asset.Creator == nil || asset.Art.JPEG && asset.Art.OriginalExtension == ""
}

// ResolveCreators fills missing credits on explicit owner previews. Prefer one
// confirmed set read for its whole manifest. An export can also contain old or
// standalone assets; ask only for actual IDs in that export. Keep the image
// usable if its credit has been removed or the provider does not answer in time.
func (c *Client) ResolveCreators(ctx context.Context, set *Set) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	bySet := make(map[Ref][]int)
	for i, asset := range set.Assets {
		if needsAssetDetails(asset) && asset.Set.ID > 0 {
			bySet[asset.Set] = append(bySet[asset.Set], i)
		}
	}
	var group errgroup.Group
	group.SetLimit(4)
	for ref, indices := range bySet {
		if ctx.Err() != nil {
			break
		}
		group.Go(func() error {
			source, err := c.Set(ctx, ref)
			if err == nil {
				assets := make([]Asset, len(indices))
				for i, index := range indices {
					assets[i] = set.Assets[index]
				}
				copyAssetDetails(assets, source)
				for i, index := range indices {
					set.Assets[index] = assets[i]
				}
			}
			return nil
		})
	}
	for i := range set.Members {
		if ctx.Err() != nil {
			break
		}
		child := &set.Members[i]
		if child.Creator.Username != "" {
			continue
		}
		group.Go(func() error {
			source, err := c.Set(ctx, child.Ref)
			if err == nil {
				child.Creator = source.Creator
				copyAssetDetails(child.Assets, source)
			}
			return nil
		})
	}
	_ = group.Wait()

	byID := make(map[string][]*Asset)
	add := func(assets []Asset) {
		for i := range assets {
			asset := &assets[i]
			if needsAssetDetails(*asset) && uuid.MatchString(asset.Art.ID) {
				byID[asset.Art.ID] = append(byID[asset.Art.ID], asset)
			}
		}
	}
	add(set.Assets)
	for _, child := range set.Members {
		add(child.Assets)
	}
	var lookups errgroup.Group
	lookups.SetLimit(4)
	for id, assets := range byID {
		if ctx.Err() != nil {
			break
		}
		lookups.Go(func() error {
			meta, err := c.assetDetails(ctx, id)
			if err == nil {
				kind, _ := strings.CutSuffix(meta.Set.Kind, "Set")
				ref := Ref{Kind: Kind(kind), ID: meta.Set.ID}
				for _, asset := range assets {
					if meta.Creator.Username != "" {
						asset.Creator, asset.Set = &meta.Creator, ref
					}
					if asset.Art.JPEG {
						asset.Art.OriginalExtension = meta.Extension
					}
				}
			}
			return nil
		})
	}
	_ = lookups.Wait()
}

type publicAssetDetails struct {
	ID        string
	Extension string
	Creator   Creator
	Set       struct {
		ID   int64
		Kind string
	}
}

func (c *Client) assetDetails(ctx context.Context, id string) (publicAssetDetails, error) {
	if !uuid.MatchString(id) {
		return publicAssetDetails{}, ErrImage
	}
	body, err := c.fetch(ctx, "/assets/"+id, maxResponse)
	if err != nil {
		return publicAssetDetails{}, err
	}
	data, err := decodeEnvelope[publicAssetDetails](body)
	if err != nil || data.ID != id {
		return publicAssetDetails{}, ErrUnavailable
	}
	return data, nil
}
