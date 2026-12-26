package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "catalog_home_release_sources"
	const schema = "CREATE TABLE catalog_home_release_sources (key BIGINT PRIMARY KEY);"
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, schema+`
CREATE TRIGGER catalog_home_sources_revision AFTER INSERT ON catalog_home_release_sources
BEGIN UPDATE catalog_section_hub_revision SET generation=generation+1 WHERE media='movie'; END;`)
	store.RegisterDialect(component, 1, store.Postgres, schema+`
CREATE FUNCTION catalog_home_sources_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN UPDATE catalog_section_hub_revision SET generation=generation+1 WHERE media='movie'; RETURN NULL; END; $$;
CREATE TRIGGER catalog_home_sources_revision AFTER INSERT ON catalog_home_release_sources
FOR EACH ROW EXECUTE FUNCTION catalog_home_sources_revision();`)
}

func observedHomeReleaseSQL(key string) string {
	return "EXISTS (SELECT 1 FROM catalog_home_release_sources hs WHERE hs.key=" + key + " LIMIT 1 OFFSET 0)"
}

type observedHomeReleaseKey struct{ catalog *Catalog }

func (c *Catalog) prepareObservedHomeReleases(ctx context.Context, keys []core.RatingKey) context.Context {
	prepared, err := c.readObservedHomeReleases(ctx, keys)
	if err != nil {
		return ctx
	}
	return prepared
}

func (c *Catalog) readObservedHomeReleases(ctx context.Context, keys []core.RatingKey) (context.Context, error) {
	if len(keys) == 0 {
		return ctx, nil
	}
	observed := make(map[core.RatingKey]bool, len(keys))
	for _, key := range keys {
		observed[key] = false
	}
	filter, args := c.keyMembership("key", false, keys)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), "SELECT key FROM catalog_home_release_sources WHERE "+filter, args...)
	if err != nil {
		return ctx, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return ctx, err
		}
		observed[key] = true
	}
	if err := rows.Err(); err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, observedHomeReleaseKey{c}, observed), nil
}

// unscopedListReleaseFacts batches the digital release fallback while
// keeping the list visibility policy independent of the caller's scope.
func (c *Catalog) unscopedListReleaseFacts(ctx context.Context, items []core.Title) (context.Context, error) {
	scope := context.Background()
	cfg := c.config()
	if cfg.ReleaseMode != config.ModeDigital {
		return scope, nil
	}
	now := c.now()
	var keys []core.RatingKey
	for i := range items {
		t := &items[i]
		if t.Type == core.TypeMovie && !t.Adult && t.IsReleased(now) && !homeReleaseVisible(t, now, cfg.HomeReleaseOffsetDays) {
			keys = append(keys, t.Key)
		}
	}
	withFacts, err := c.readObservedHomeReleases(ctx, keys)
	if err != nil {
		return nil, err
	}
	if observed, ok := withFacts.Value(observedHomeReleaseKey{c}).(map[core.RatingKey]bool); ok {
		scope = context.WithValue(scope, observedHomeReleaseKey{c}, observed)
	}
	return scope, nil
}

func (c *Catalog) observedHomeRelease(ctx context.Context, key core.RatingKey) bool {
	if observed, _ := ctx.Value(observedHomeReleaseKey{c}).(map[core.RatingKey]bool); observed != nil {
		if found, checked := observed[key]; checked {
			return found
		}
	}
	if fact, ok := c.visibilityEvidence(ctx, key); ok && fact.releaseChecked {
		return fact.observedRelease
	}
	var found bool
	err := c.db.QueryRowContext(ctx, "SELECT "+observedHomeReleaseSQL("?"), key).Scan(&found)
	return err == nil && found
}
