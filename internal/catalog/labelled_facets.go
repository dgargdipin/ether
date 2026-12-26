package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

type labelledFacetRevision struct {
	policy, moviePublication int64
}

func readLabelledFacetRevision(ctx context.Context, db *sql.DB, movieStudio bool) (labelledFacetRevision, error) {
	var revision labelledFacetRevision
	if movieStudio {
		// Home-release observations can admit a movie without updating the
		// viewer policy epoch. Read both generations from the same snapshot.
		err := db.QueryRowContext(ctx, `SELECT generation, `+SectionHubRevisionSQL(store.SQLite, "movie", "generation")+`
			FROM viewer_policy_generation WHERE id=1`).Scan(&revision.policy, &revision.moviePublication)
		return revision, err
	}
	var err error
	revision.policy, err = viewerpolicy.Read(ctx, db)
	return revision, err
}

func (c *Catalog) cacheableLabelledFacet(f core.Filter) bool {
	return store.DialectOf(c.db) == store.SQLite &&
		(f.Type == core.TypeMovie || f.Type == core.TypeShow) &&
		c.hasLiveCollectionLabels(f) && !filterHasViewerState(f) &&
		len(f.CatalogueSources) == 0 && f.CollectionMembers == 0 &&
		!directBrowseEvidence(f) && !otherBrowseEvidence(f)
}

// A share label can change when an owner edits a tag or collection outside
// the catalogue writer. Only reuse the exact filter under its durable policy
// revision. The ordinary facet cache can serve stale counts during a recount,
// which could make a revoked facet value visible here.
func (c *Catalog) labelledFacet(ctx context.Context, f core.Filter, facet string) ([]core.FacetValue, error) {
	db := c.metadataReader(ctx)
	movieStudio := facet == "studioAll" && f.Type == core.TypeMovie
	revision, err := readLabelledFacetRevision(ctx, db, movieStudio)
	if err != nil || revision.policy <= 0 {
		return c.countFacet(ctx, f, facet)
	}
	key := "labelled-facet|" + facet + "|" + c.browseAvailabilityPolicyKey(f) + "|" + browseFilterKey(f)
	gen, minute := c.writeGen.Load(), c.minuteBucket()
	c.cacheMu.RLock()
	entry, ok := c.facetCache[key]
	c.cacheMu.RUnlock()
	if ok && entry.gen == gen && entry.minute == minute && entry.labelRevision == revision {
		if current, err := readLabelledFacetRevision(ctx, db, movieStudio); err == nil && current == revision && c.writeGen.Load() == gen {
			return append([]core.FacetValue{}, entry.vals...), nil
		}
		return c.countFacet(ctx, f, facet)
	}

	vals, err := c.countFacet(ctx, f, facet)
	if err != nil {
		return nil, err
	}
	// studioAll returns the full vocabulary. Bound the cache entry to the
	// size of the ordinary studio facet while returning every result.
	if facet == "studioAll" && len(vals) > 200 {
		return vals, nil
	}
	if current, err := readLabelledFacetRevision(ctx, db, movieStudio); err == nil && current == revision && c.writeGen.Load() == gen {
		entry := cachedFacet{vals: append([]core.FacetValue{}, vals...), gen: gen, minute: minute, labelRevision: revision}
		c.cacheMu.Lock()
		if _, exists := c.facetCache[key]; !exists && len(c.facetCache) >= 512 {
			c.facetCache = map[string]cachedFacet{}
		}
		c.facetCache[key] = entry
		c.cacheMu.Unlock()
	}
	return vals, nil
}
