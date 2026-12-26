package catalog

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A document frequency answers the total when the full kind is in scope
// and its dates and aliases cannot remove a posting. Owner status alone
// does not establish that: owners can search a custom library or apply
// the release gate and the same request filters as another viewer.
func (c *Catalog) canUseStoredFrequency(ctx context.Context, filters []core.Filter) ([]core.MediaType, bool, error) {
	if core.CatalogViewerRestricted(ctx) || len(filters) == 0 {
		return nil, false, nil
	}
	cfg, now := c.config(), c.now().Unix()
	release, _ := c.searchRootReleaseSQL("t")
	if c.orPlaybackPin(ctx, "t", release) != release {
		// Playback pins can temporarily admit an undated or future
		// title. Let the shared exact count apply that overlay.
		return nil, false, nil
	}
	var types []core.MediaType
	for _, f := range filters {
		if f.Type != core.TypeMovie && f.Type != core.TypeShow && f.Type != core.TypeSeason && f.Type != core.TypeEpisode {
			return nil, false, nil
		}
		types = append(types, f.Type)
		if f.Type == core.TypeEpisode || f.Type == core.TypeSeason {
			// A zero frequency for this kind needs no admission proof.
			// The caller checks it before using the root shortcut.
			continue
		}
		f = c.viewerPaging(ctx, f)
		f.SearchVisibility = true
		if !f.CatalogCandidates {
			if policy := c.libraryViewerPolicy(ctx, f, f.CatalogViewerID, true); !policy.Passive() {
				return nil, false, nil
			}
			// Leave the proven pass-through rule out of the predicate
			// comparison below. The actual page still compiles it.
			f.CatalogCandidates = true
		}
		conditions, _, err := c.browseConditions(ctx, f, false, browseAllTiers, cfg, now, false, true, nil)
		if err != nil {
			return nil, false, err
		}
		if slices.ContainsFunc(conditions, func(condition string) bool {
			switch condition {
			case "t.adult=0", "t.type=?", "1=1", release:
				return false
			default:
				return true
			}
		}) {
			return nil, false, nil
		}
	}
	return types, true, nil
}

type storedFrequencyCount struct {
	coverage string
	extras   []storedPostingArm
	live     map[core.RatingKey]core.TitleNameRank
}

// readStoredFrequencyTotal uses a bounded set of frequency, scope and live
// key probes. Optional sources can still add exact counts of results outside
// the counted coverage.
func (c *Catalog) readStoredFrequencyTotal(ctx context.Context, arms []storedPostingArm, live []rootSearchRank,
	filters []core.Filter, page *core.CanonicalSearchPage) (storedFrequencyCount, error) {
	var coverage string
	var extraArms []storedPostingArm
	for _, arm := range arms {
		if arm.coverage {
			coverage = arm.gram
		} else {
			extraArms = append(extraArms, arm)
		}
	}
	if coverage == "" {
		return storedFrequencyCount{}, nil
	}
	kinds, safe, err := c.canUseStoredFrequency(ctx, filters)
	if err != nil || !safe {
		return storedFrequencyCount{}, err
	}

	term := coverage[2:]
	exact := "n:" + term
	shortTerm := strings.HasPrefix(coverage, "w:")
	movie, show := slices.Contains(kinds, core.TypeMovie), slices.Contains(kinds, core.TypeShow)
	season, episode := slices.Contains(kinds, core.TypeSeason), slices.Contains(kinds, core.TypeEpisode)
	var counts, roots, allKinds []string
	for _, entry := range []struct {
		inScope bool
		column  string
		kind    string
		root    bool
	}{
		{movie, "(movies-undated_movies)", "movie", true},
		{show, "(shows-undated_shows)", "show", true},
		{season, "seasons", "season", false},
		{episode, "episodes", "episode", false},
	} {
		if entry.inScope {
			counts = append(counts, entry.column)
			allKinds = append(allKinds, "'"+entry.kind+"'")
			if entry.root {
				roots = append(roots, "'"+entry.kind+"'")
			}
		}
	}
	quantity := strings.Join(counts, "+")
	dialect := store.DialectOf(c.db)
	extra := "FALSE"
	var extraArgs []any
	if len(extraArms) > 0 {
		var extraPreds []string
		for _, arm := range extraArms {
			pred, bind := arm.gramWhere("f")
			extraPreds = append(extraPreds, "("+pred+")")
			extraArgs = append(extraArgs, bind...)
		}
		if dialect == store.Postgres {
			// One probe per arm: an OR of gram ranges over the summed
			// relation would walk the whole gram index under a filter.
			for i, pred := range extraPreds {
				extraPreds[i] = "EXISTS(SELECT 1 FROM " + searchFrequencyFrom(dialect, "f") + " WHERE " + pred + " AND f.documents>0 LIMIT 1 OFFSET 0)"
			}
			extra = "(" + strings.Join(extraPreds, " OR ") + ")"
		} else {
			extra = "EXISTS(SELECT 1 FROM " + searchFrequencyFrom(dialect, "f") + " WHERE (" + strings.Join(extraPreds, " OR ") + ") AND f.documents>0 LIMIT 1 OFFSET 0)"
		}
	}

	// Date counters come from the document frequency. For future dates,
	// seek the title-date index and probe only those title keys against
	// the term. Expiry at the current date needs no catalogue write.
	var args []any
	frequency := func(gram string) string {
		args = append(args, gram)
		return "COALESCE((SELECT " + quantity + " FROM " + searchFrequencyFrom(dialect, "") + " WHERE gram=?),0)"
	}
	totalSQL, exactSQL := frequency(coverage), frequency(exact)

	nowUnix := c.now().Unix()
	showUpcomingMovies := c.config().ShowUpcomingMovies
	var hasNamedExpr string
	if shortTerm {
		namedSQL := frequency("h:" + term)
		hasNamedExpr = "(" + namedSQL + ">future.named)"
	} else {
		var futureExcl string
		var futureExclArgs []any
		if showUpcomingMovies {
			futureExcl = " AND NOT (p.kind='show' AND EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=p.key AND t.release_known=1 AND t.released_ts>? LIMIT 1 OFFSET 0))"
			futureExclArgs = []any{nowUnix}
		} else {
			futureExcl = " AND NOT EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=p.key AND t.release_known=1 AND t.released_ts>? LIMIT 1 OFFSET 0)"
			futureExclArgs = []any{nowUnix}
		}
		hasNamedExpr = "EXISTS(SELECT 1 FROM catalog_search_postings p WHERE p.gram=? AND p.tier<=2 AND p.undated=0 AND p.kind IN (" +
			strings.Join(allKinds, ",") + ")" + futureExcl + " LIMIT 1 OFFSET 0)"
		args = append(args, coverage)
		args = append(args, futureExclArgs...)
	}

	args = append(args, extraArgs...)

	var uncoveredChecks []string
	if season || episode {
		var children []string
		if season {
			children = append(children, "seasons")
		}
		if episode {
			children = append(children, "episodes")
		}
		uncoveredChecks = append(uncoveredChecks, "EXISTS(SELECT 1 FROM "+searchFrequencyFrom(dialect, "")+" WHERE gram=? AND "+strings.Join(children, "+")+">0)")
		args = append(args, coverage)
	}
	if !shortTerm {
		// Multi-word titles that join across a space to equal term (for example
		// "Al Pha" -> n:alpha) have n:<term> without v:<term>; fall back to the
		// shared exact count when such a row exists.
		uncoveredChecks = append(uncoveredChecks,
			"EXISTS(SELECT 1 FROM catalog_search_postings p WHERE p.gram=? AND NOT EXISTS(SELECT 1 FROM catalog_search_postings v WHERE v.key=p.key AND v.gram=? LIMIT 1 OFFSET 0) LIMIT 1 OFFSET 0)")
		args = append(args, exact, coverage)
	}
	uncoveredSQL := "FALSE"
	if len(uncoveredChecks) > 0 {
		uncoveredSQL = "(" + strings.Join(uncoveredChecks, " OR ") + ")"
	}

	var future []string
	for _, kind := range roots {
		if kind == "'movie'" && showUpcomingMovies {
			continue
		}
		future = append(future, "SELECT (SELECT p.tier FROM catalog_search_postings p WHERE p.key=t.key AND p.gram=?) AS tier "+
			"FROM catalog_titles t"+c.indexedBy("catalog_search_root_release_scope")+" WHERE t.type="+kind+" AND t.adult=0 AND t.release_known=1 AND t.released_ts>?")
		args = append(args, coverage, nowUnix)
	}
	futureSQL := "SELECT 0 AS total,0 AS exact,0 AS named"
	if len(future) > 0 {
		futureSQL = "SELECT COUNT(tier) AS total,COUNT(CASE WHEN tier=0 THEN 1 END) AS exact," +
			"COUNT(CASE WHEN tier<=2 THEN 1 END) AS named FROM (" + strings.Join(future, " UNION ALL ") + ") AS future_hits"
	}
	query := "SELECT " + totalSQL + "-future.total," + exactSQL + "-future.exact," + hasNamedExpr +
		"," + extra + "," + uncoveredSQL + " FROM (" + futureSQL + ") AS future"
	var total, exactTotal int
	var hasNamed, uncovered, hasExtras bool
	db := c.metadataReader(ctx)
	if err := db.QueryRowContext(ctx, store.PlanOnce(db, query), args...).Scan(&total, &exactTotal, &hasNamed, &hasExtras, &uncovered); err != nil {
		return storedFrequencyCount{}, err
	}
	if uncovered {
		return storedFrequencyCount{}, nil
	}
	page.Total, page.ExactTitlePrefix = total, exactTotal
	page.Named = hasNamed || exactTotal > 0
	result := storedFrequencyCount{coverage: coverage}
	if hasExtras {
		result.extras = extraArms
	}
	if len(live) == 0 {
		return result, nil
	}

	keys := make([]core.RatingKey, len(live))
	for i, row := range live {
		keys[i] = row.key
	}
	in, bind := c.keyMembership("p.key", false, keys)
	typed := strings.Join(roots, ",")
	if typed == "" {
		return result, nil
	}
	release, releaseArgs := c.searchRootReleaseSQL("t")
	liveArgs := append([]any{coverage}, bind...)
	liveArgs = append(liveArgs, releaseArgs...)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), "SELECT p.key,CASE WHEN p.tier=0 THEN 2 ELSE 0 END "+
		"FROM catalog_search_postings p JOIN catalog_titles t ON t.key=p.key WHERE p.gram=? AND p.kind IN ("+
		typed+") AND "+in+" AND "+release, liveArgs...)
	if err != nil {
		return storedFrequencyCount{}, err
	}
	defer rows.Close()
	result.live = make(map[core.RatingKey]core.TitleNameRank, len(live))
	for rows.Next() {
		var key core.RatingKey
		var rank core.TitleNameRank
		if err := rows.Scan(&key, &rank); err != nil {
			return storedFrequencyCount{}, err
		}
		result.live[key] = rank
	}
	return result, rows.Err()
}
