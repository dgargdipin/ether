package app

import (
	"context"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediux"
)

// Sync checks an applied set on the owner's request. It prepares a regular
// preview for confirmation and never applies artwork itself.
func (m *ownerMediUX) Sync(ctx context.Context, owner int64, id string) (any, error) {
	app, err := m.app.artwork.ReadMediUXApplication(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	if !app.SyncAvailable() {
		return nil, core.ErrUnsupported
	}
	set, err := m.client.Set(ctx, app.Set)
	if err != nil {
		return nil, err
	}
	m.client.ResolveCreators(ctx, &set)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	assets, err := m.resolve(ctx, owner, app.Target, set)
	if err != nil {
		return nil, err
	}
	selected, conflicts := mediuxSyncSelection(app, assets)
	ids := make([]string, 0, len(selected))
	for _, asset := range selected {
		ids = append(ids, asset.ID)
	}
	var preview any
	if len(ids) > 0 {
		preview, err = m.savePreview(ctx, owner, app.Target, set, assets)
		if err != nil {
			return nil, err
		}
	}
	if conflicts == nil {
		conflicts = []artworkservice.MediUXConflict{}
	}
	return map[string]any{"application": mediuxApplicationWire(app), "preview": preview,
		"changed": len(ids), "changedAssetIds": ids, "conflicts": conflicts}, nil
}

// A sync can update a chosen slot or add a newly discovered season or episode
// in a chosen show and category. It never opts a boxset into additional titles.
func mediuxSyncSelection(app artworkservice.MediUXApplication, assets []artworkservice.MediUXPreviewAsset) ([]artworkservice.MediUXPreviewAsset, []artworkservice.MediUXConflict) {
	old := make(map[string]artworkservice.MediUXAppliedAsset, len(app.Assets))
	slots := make(map[artworkservice.MediUXSlot]bool, len(app.Assets)+len(app.Excluded))
	for _, slot := range app.Excluded {
		slots[slot] = true
	}
	active := make(map[artworkservice.MediUXSyncGroup]bool)
	for _, asset := range app.Assets {
		old[asset.ID] = asset
		slots[artworkservice.MediUXSlot{Target: asset.Key, Kind: asset.Source.Kind}] = true
		if asset.Status == "applied" {
			active[asset.SyncGroup()] = true
		}
	}
	var selected []artworkservice.MediUXPreviewAsset
	var conflicts []artworkservice.MediUXConflict
	for _, asset := range assets {
		if asset.Block != "" {
			continue
		}
		if prev, ok := old[asset.ID]; ok {
			switch {
			case prev.Status == "edited_after":
				conflicts = append(conflicts, artworkservice.MediUXConflict{AssetID: asset.ID, Reason: "edited_after"})
			case prev.Status == "applied" && prev.Source.Art.ID != asset.Source.Art.ID:
				asset.Version = prev.Version
				selected = append(selected, asset)
			}
			continue
		}
		if asset.Source.Kind != mediux.SeasonPoster && asset.Source.Kind != mediux.TitleCard {
			continue
		}
		key := artworkservice.MediUXSlot{Target: asset.Key, Kind: asset.Source.Kind}
		if active[asset.SyncGroup()] && !slots[key] {
			if asset.Version != "" {
				conflicts = append(conflicts, artworkservice.MediUXConflict{AssetID: asset.ID, Reason: "edited_after"})
				continue
			}
			slots[key] = true
			selected = append(selected, asset)
		}
	}
	return selected, conflicts
}
