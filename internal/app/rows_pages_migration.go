package app

import (
	"context"
	"fmt"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/personalize"
)

// migrateRowsPages runs the one-time rows-pages-v1 migration: the old Home
// layout, the collections' publication targets and the Ether-managed
// discovery collections become Recommendations pages; collections keep
// only "Browse in apps"; add-on imports and the Jellyfin/Emby Home settings
// drop their row placement. It runs once per database (a failed run is
// retried at the next start) and is deleted when upgrades from 0.3.20 end.
func (a *App) migrateRowsPages(ctx context.Context) error {
	if a.personalize == nil {
		return nil
	}
	state, err := a.personalize.MigrationState(ctx, personalize.RowsPagesMigration)
	if err != nil || state == "done" {
		return err
	}
	const pagesSaved = "pages-saved"
	if state != pagesSaved {
		var placements []personalize.LegacyCollectionPlacement
		if a.collections != nil {
			legacy, err := a.collections.LegacyPlacements(ctx)
			if err != nil {
				return fmt.Errorf("collections: read old placements: %w", err)
			}
			for _, p := range legacy {
				placements = append(placements, personalize.LegacyCollectionPlacement{ID: p.ID, MediaType: p.MediaType, Enabled: p.Enabled,
					HomeRow: p.HomeRow, SectionRow: p.SectionRow, Viewers: p.Viewers, When: p.When})
			}
		}
		n, err := a.personalize.MigrateRowsPages(ctx, placements)
		if err != nil {
			return err
		}
		// Keep the old targets until the pages are durable. On retry, leave
		// the saved pages alone and resume the idempotent cleanup.
		if err := a.personalize.SetMigrationState(ctx, personalize.RowsPagesMigration, pagesSaved); err != nil {
			return err
		}
		a.log.Info("recommendations: moved Home layout and collection rows onto Recommendations pages", "pages", n, "collections", len(placements))
	}
	// The Ether-managed discovery collections are built-in sources now.
	if a.collections != nil {
		if err := a.collections.ClearLegacyPlacements(ctx); err != nil {
			return fmt.Errorf("collections: clear old placements: %w", err)
		}
		if err := a.collections.DeleteRetired(ctx, personalize.RetiredDiscoveryIDs()); err != nil {
			return fmt.Errorf("collections: delete discovery collections: %w", err)
		}
	}
	// Jellyfin and Emby rows come from Home now: their own row lists go.
	if err := a.cfg.Update(func(c *config.Config) error {
		for _, id := range []string{"jellyfin", "emby"} {
			fe, ok := c.Frontends[id]
			if !ok || fe.Settings == nil {
				continue
			}
			delete(fe.Settings, "homeRows")
			delete(fe.Settings, "homeRowKinds")
			c.Frontends[id] = fe
		}
		return nil
	}); err != nil {
		return fmt.Errorf("config: drop Jellyfin/Emby home row settings: %w", err)
	}
	return a.personalize.SetMigrationState(ctx, personalize.RowsPagesMigration, "done")
}

func (a *App) migrateFeaturedBannerSetting(ctx context.Context) error {
	state, err := a.personalize.MigrationState(ctx, personalize.FeaturedBannerMigration)
	if err != nil || state != "off" {
		return err
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		fe := ensureFrontendEntry(c, "vela")
		if fe.Settings == nil {
			fe.Settings = map[string]any{}
		}
		if _, set := fe.Settings["featuredBanner"]; !set {
			fe.Settings["featuredBanner"] = false
			fe.CapabilitiesRevision++
			c.Frontends["vela"] = fe
		}
		return nil
	}); err != nil {
		return err
	}
	return a.personalize.SetMigrationState(ctx, personalize.FeaturedBannerMigration, "done")
}
