package catalog

import (
	"context"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

const withoutGateEvidence = "no published admissions"

// Track published admissions for the catalogue scope. The gate can only
// change membership for titles within its evidence window. Compare their
// membership against the same filter with a policy that has no admissions.
func (c *Catalog) trackBrowseGate(ctx context.Context, f core.Filter, now int64) {
	expiry := responseexpiry.From(ctx)
	if !expiry.TracksAvailability() {
		return
	}
	if f.GateSeedCutoff != 0 || f.GateShowAired && f.GatePolicy == "" || hasConsoleGate(f) ||
		f.HiddenMovieSeq != 0 || f.HiddenShowSeq != 0 || f.HiddenEpisodeSeq != 0 ||
		(f.Type != "" && f.Type != core.TypeMovie && f.Type != core.TypeShow) {
		expiry.RequireAvailabilityFallback()
		return
	}
	if ownedLibrarySource(f) || f.GatePolicy == "" || f.MovieGateCutoff == 0 && f.ShowGateCutoff == 0 {
		return
	}
	withoutEvidence := f
	withoutEvidence.GatePolicy = withoutGateEvidence
	cfg := c.config()
	actual, args, err := c.browseWhereTier(ctx, f, false, browseAllTiers, cfg, now)
	if err != nil {
		expiry.RequireAvailabilityFallback()
		return
	}
	absent, absentArgs, err := c.browseWhereTier(ctx, withoutEvidence, false, browseAllTiers, cfg, now)
	if err != nil {
		expiry.RequireAvailabilityFallback()
		return
	}
	recent := "((t.type='movie' AND t.released_ts>?) OR (t.type='show' AND t.released_ts>?))"
	var bind []any
	switch {
	case f.Type == core.TypeMovie || f.ShowGateCutoff == 0:
		recent = "t.type='movie' AND t.released_ts>? AND t.key IN (SELECT rating_key FROM availability_gate WHERE closed=0)"
		bind = []any{f.MovieGateCutoff}
	case f.Type == core.TypeShow || f.MovieGateCutoff == 0:
		recent, bind = "t.type='show' AND t.released_ts>?", []any{f.ShowGateCutoff}
	default:
		bind = []any{f.MovieGateCutoff, f.ShowGateCutoff}
	}
	// The titles the filter admits less those it admits without the gate's
	// evidence, as a set difference. "actual AND NOT (absent)" put absent's
	// subqueries (a genre's EXISTS, say) under NOT, where PostgreSQL cannot
	// plan them as semi-joins and may hash all of their table instead. Each
	// side here keeps them top-level. A title absent cannot decide (NULL) is
	// kept rather than dropped, which only tracks more titles.
	query := "SELECT t.key FROM catalog_titles t WHERE " + recent + " AND (" + actual + ")" +
		" EXCEPT SELECT t.key FROM catalog_titles t WHERE " + recent + " AND (" + absent + ") ORDER BY 1"
	recentArgs := bind
	bind = append(append([]any{}, recentArgs...), args...)
	bind = append(bind, recentArgs...)
	bind = append(bind, absentArgs...)
	revision := c.consoleGateGen.Load()
	original, err := c.hashEvidenceKeys(ctx, query, bind)
	if err != nil {
		expiry.RequireAvailabilityFallback()
		return
	}
	var mu sync.Mutex
	valid := true
	expiry.Depend(responseexpiry.Checks{func(ctx context.Context) bool {
		mu.Lock()
		defer mu.Unlock()
		current := c.consoleGateGen.Load()
		if revision == current {
			return valid
		}
		digest, err := c.hashEvidenceKeys(ctx, query, bind)
		if err != nil {
			return false
		}
		revision, valid = current, digest == original
		return valid
	}})
}
