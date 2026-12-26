package ratings

import (
	"context"
	"maps"

	"github.com/braedonsaunders/ether/internal/core"
	ratingkit "github.com/braedonsaunders/ether/internal/frontend/kit/ratings"
)

type settingsSnapshotKey struct{ service *Service }
type settingsSnapshot struct {
	value Settings
	err   error
}

type pageSnapshotKey struct{ service *Service }
type pageSnapshot struct {
	provider string
	rows     map[core.RatingKey]cacheRow
}

// WithSettingsSnapshot reads settings once for a bounded render. It avoids a
// database round trip per tile without keeping settings stale across requests.
func (s *Service) WithSettingsSnapshot(ctx context.Context) context.Context {
	if _, ok := ctx.Value(settingsSnapshotKey{s}).(settingsSnapshot); ok {
		return ctx
	}
	value, err := s.settings(ctx)
	return context.WithValue(ctx, settingsSnapshotKey{s}, settingsSnapshot{value, err})
}

// WithPage snapshots settings and preloads cached badges for titles so a list
// or poster grid performs at most one ratings_cache query for the page.
func (s *Service) WithPage(ctx context.Context, titles []core.Title) context.Context {
	if s == nil {
		return ctx
	}
	ctx = s.WithSettingsSnapshot(ctx)
	cfg, err := s.settings(ctx)
	if err != nil || !cfg.Enabled || len(titles) == 0 {
		return ctx
	}
	provider := cacheProvider(cfg)
	prev, _ := ctx.Value(pageSnapshotKey{s}).(pageSnapshot)
	if prev.provider != provider {
		prev = pageSnapshot{}
	}
	var missing []core.RatingKey
	seen := make(map[core.RatingKey]bool, len(titles))
	for _, title := range titles {
		key := title.Key
		if _, checked := prev.rows[key]; key != 0 && !checked && !seen[key] {
			missing = append(missing, key)
			seen[key] = true
		}
	}
	if len(missing) == 0 {
		return ctx
	}
	rows, err := s.readCachePage(ctx, missing, provider)
	if err != nil {
		return ctx
	}
	for _, key := range missing {
		// A missing row is also a complete answer. Each card's identity
		// is validated when it reads this snapshot, even if other shelves
		// carry different metadata for the same title key.
		if _, found := rows[key]; !found {
			rows[key] = cacheRow{}
		}
	}
	maps.Copy(rows, prev.rows)
	return context.WithValue(ctx, pageSnapshotKey{s}, pageSnapshot{provider: provider, rows: rows})
}

// NeedsPosterLookup uses the render's existing cache snapshot. A fresh empty
// result is a provider answer, so it does not keep demanding new lookups.
func (s *Service) NeedsPosterLookup(ctx context.Context, title *core.Title, sources []string) bool {
	snapshot, _ := ctx.Value(pageSnapshotKey{s}).(pageSnapshot)
	row, checked := snapshot.rows[title.Key]
	if !checked {
		return false
	}
	cfg, err := s.settings(ctx)
	if err != nil || !cfg.Enabled || snapshot.provider != cacheProvider(cfg) || row.servable(cfg, sourceOf(title), s.o.Now()) {
		return false
	}
	if sources == nil {
		sources = []string{cfg.Critic, cfg.Audience}
	}
	for _, provider := range []string{cfg.Provider, cfg.BackupProvider} {
		if !eligible(title, provider) {
			continue
		}
		for _, source := range sources {
			if source == CataloguePosterSource() && ratingkit.CatalogueBadge(title) != nil {
				continue
			}
			if suppliesPosterRating(provider, source) {
				return true
			}
		}
	}
	return false
}
