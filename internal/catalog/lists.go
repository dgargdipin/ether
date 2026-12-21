package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func (c *Catalog) upsertSummaries(ctx context.Context, titles []core.Title, browsable bool) error {
	return c.upsertSummaryBatch(ctx, titles, browsable, false)
}

func (c *Catalog) upsertSummaryBatch(ctx context.Context, titles []core.Title, browsable, preserveDetailed bool) error {
	if browsable {
		return c.upsertMany(ctx, titles, upsertOpts{browsable: true, preserveDetailed: preserveDetailed})
	}
	// Retain each title's threshold. Keep a single transaction in HA to
	// avoid extra network round trips per tile.
	if len(titles) == 0 {
		return nil
	}
	// Concurrent nodes may refresh overlapping lists in different rank order.
	// Take row locks in key order, while the caller retains its display order.
	titles = append([]core.Title(nil), titles...)
	sort.SliceStable(titles, func(i, j int) bool { return titles[i].Key < titles[j].Key })
	postgres := store.DialectOf(c.db) == store.Postgres
	write := func(start, end int) (time.Duration, error) {
		now := c.now().Unix()
		items := make([]upsertItem, end-start)
		for i, t := range titles[start:end] {
			items[i] = upsertItem{t: t, o: upsertOpts{browsable: c.meetsThreshold(t), preserveDetailed: preserveDetailed, postgres: postgres}}
		}
		var budget time.Duration
		if !postgres && len(items) > 1 {
			budget = catalogWriteChunkBudget
		}
		held, err := c.runWriteChunk(ctx, budget, func(ctx context.Context, tx *sql.Tx) error {
			for _, item := range items {
				if err := upsertOne(ctx, tx, item.t, item.o, now); err != nil {
					return err
				}
			}
			return nil
		})
		if err == nil {
			c.writeGen.Add(1)
		}
		return held, err
	}
	if postgres {
		_, err := write(0, len(titles))
		return err
	}
	return c.writeSummaryChunks(ctx, len(titles), write)
}

func limitTitles(items []core.Title, limit int) []core.Title {
	if limit > 0 && len(items) > limit {
		return items[:limit]
	}
	if items == nil {
		return []core.Title{}
	}
	return items
}

// reloadSummaries retains the source order and fallback used by the old
// per-title reads, while hydrating all saved summaries in bounded batches.
// It deliberately does not apply browse visibility: Collection may include
// future members, and its caller applies its own policy.
func (c *Catalog) reloadSummaries(ctx context.Context, titles []core.Title) []core.Title {
	if len(titles) == 0 {
		return titles
	}
	_, gen := c.snapshotTimeAndGeneration(ctx)
	minute := c.minuteBucket()
	byKey := make(map[core.RatingKey]core.Title, len(titles))
	missing := make([]core.RatingKey, 0, len(titles))
	seen := make(map[core.RatingKey]bool, len(titles))
	for _, t := range titles {
		if seen[t.Key] {
			continue
		}
		seen[t.Key] = true
		if cached, ok := c.snapshotTitle(ctx, t.Key, gen, minute); ok {
			byKey[t.Key] = cached
			continue
		}
		missing = append(missing, t.Key)
	}
	if len(missing) > 0 {
		const batch = 200
		var hydrated []core.Title
		for chunk := range store.Chunks(missing, batch) {
			args := make([]any, len(chunk))
			for i, key := range chunk {
				args[i] = int64(key)
			}
			ph, bound := c.hydrationKeys(args)
			rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `SELECT `+titleCols+` FROM catalog_titles WHERE key IN (`+ph+`)`, bound...)
			if err != nil {
				return c.reloadSummariesIndividually(ctx, titles)
			}
			var found []core.Title
			for rows.Next() {
				st, err := scanTitle(rows)
				if err != nil {
					rows.Close()
					return c.reloadSummariesIndividually(ctx, titles)
				}
				found = append(found, st.t)
			}
			err = rows.Err()
			rows.Close()
			if err != nil || c.hydrateSlice(ctx, found) != nil {
				return c.reloadSummariesIndividually(ctx, titles)
			}
			for _, t := range found {
				byKey[t.Key] = t
				hydrated = append(hydrated, t)
			}
		}
		if len(hydrated) > 0 {
			if deferred, _ := ctx.Value(deferAiredCountsKey{}).(bool); !deferred {
				c.rememberTitleSnapshots(ctx, gen, minute, hydrated)
			}
		}
	}
	out := make([]core.Title, 0, len(titles))
	for _, t := range titles {
		if found, ok := byKey[t.Key]; ok {
			out = append(out, found)
		} else {
			out = append(out, t)
		}
	}
	return out
}

func (c *Catalog) reloadSummariesIndividually(ctx context.Context, titles []core.Title) []core.Title {
	out := make([]core.Title, 0, len(titles))
	for _, t := range titles {
		if st, err := c.loadByKey(ctx, t.Key); err == nil {
			out = append(out, st.t)
		} else {
			out = append(out, t)
		}
	}
	return out
}

// reloadSearchRows retains reloadSummaries' source order and missing-row
// fallback, without fetching facts before the merged ranking is known.
func (c *Catalog) reloadSearchRows(ctx context.Context, titles []core.Title) []core.Title {
	byKey := make(map[core.RatingKey]core.Title, len(titles))
	const batch = 200
	for chunk := range store.Chunks(titles, batch) {
		part := chunk
		args := make([]any, len(part))
		for i := range part {
			args[i] = int64(part[i].Key)
		}
		rows, err := c.db.QueryContext(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE key IN (`+placeholders(len(args))+`)`, args...)
		if err != nil {
			return c.reloadSummaries(ctx, titles)
		}
		for rows.Next() {
			st, err := scanTitle(rows)
			if err != nil {
				rows.Close()
				return c.reloadSummaries(ctx, titles)
			}
			byKey[st.t.Key] = st.t
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return c.reloadSummaries(ctx, titles)
		}
	}
	out := make([]core.Title, 0, len(titles))
	for _, t := range titles {
		if row, ok := byKey[t.Key]; ok {
			t = row
		}
		out = append(out, t)
	}
	return out
}

// A search waits at most searchRemoteWait for TMDB when the mirror has too
// few matches, and searchRemoteGrace when it already has enough.
const (
	// searchChildDiscount ranks a season or episode found by its own name
	// after the films, series and people that match as well: the many talk
	// show episodes called "Tom Hanks" follow his films, and episodes of
	// other series called "Breaking Bad" follow the series and its film.
	searchChildDiscount  = 0.82
	searchRemoteWait     = time.Second
	searchRemoteGrace    = 150 * time.Millisecond
	coldSourceSearchWait = 2 * time.Second
)

// Search combines indexed titles with hits from configured metadata sources.
func (c *Catalog) Search(ctx context.Context, query string, types []core.MediaType, limit int) ([]core.Title, error) {
	return c.searchWithOpts(ctx, query, types, limit, false)
}

// SearchAll searches local and remote titles without applying browse-shelf
// visibility or home-release gating (used when importing external watch state).
func (c *Catalog) SearchAll(ctx context.Context, query string, types []core.MediaType, limit int) ([]core.Title, error) {
	return c.searchWithOpts(ctx, query, types, limit, true)
}

func (c *Catalog) searchWithOpts(ctx context.Context, query string, types []core.MediaType, limit int, unfiltered bool) (items []core.Title, err error) {
	defer core.MeasureSearch(ctx, "catalog")()
	query = strings.TrimSpace(query)
	if query == "" {
		return []core.Title{}, nil
	}
	if limit <= 0 {
		limit = 20
	}
	if start := debuggate.Start(ctx, c.log); !start.IsZero() {
		defer func() {
			c.log.DebugContext(ctx, "catalog: search", "results", len(items), "types", len(types),
				"limit", limit, "unfiltered", unfiltered, "took", time.Since(start), "outcome", logredact.ErrorKind(err))
		}()
	}
	coldCtx := ctx
	if core.ColdSearch(ctx) && c.TMDBConfigured() {
		// Share the allowance across provider search, an exact release
		// check and any retry for a trailing year.
		coldCtx = WithReadWaitBudget(core.WithoutLocalResponse(ctx), 75*time.Millisecond)
	} else if core.ExplicitSearch(ctx) && !c.TMDBConfigured() {
		// A query with a trailing year can take two passes. Both share
		// the same provider allowance.
		coldCtx = WithReadWaitBudget(ctx, coldSourceSearchWait)
	}
	title, year := searchTitleYear(query)
	// Preserve literal titles such as Blade Runner 2049. If a year query
	// misses locally, spend its single TMDB lookup on the title portion.
	skipTMDB := year != 0 && boundedExplicitTMDB(ctx)
	items, err = c.searchTitlesOpts(ctx, coldCtx, query, types, limit, 0, unfiltered, skipTMDB)
	if err != nil || len(items) > 0 {
		return items, err
	}
	if year == 0 {
		return items, nil
	}
	return c.searchTitlesOpts(ctx, coldCtx, title, types, limit, year, unfiltered, false)
}

// Only interpret a final, separated year after the literal query found nothing.
// Numeric titles and titles such as Blade Runner 2049 retain their literal match.
func searchTitleYear(query string) (string, int) {
	split := strings.LastIndexAny(query, " \t\n\r")
	if split < 1 {
		return query, 0
	}
	title, suffix := strings.TrimSpace(query[:split]), query[split+1:]
	if strings.HasPrefix(suffix, "(") && strings.HasSuffix(suffix, ")") {
		suffix = suffix[1 : len(suffix)-1]
	}
	if title == "" || len(suffix) != 4 {
		return query, 0
	}
	year, err := strconv.Atoi(suffix)
	if err != nil || year < 1900 || year > 2099 {
		return query, 0
	}
	return title, year
}

func (c *Catalog) searchTitlesOpts(ctx, coldCtx context.Context, query string, types []core.MediaType, limit, year int, unfiltered, skipTMDB bool) ([]core.Title, error) {
	providerCtx := ctx
	if core.ColdSearch(ctx) && c.TMDBConfigured() {
		providerCtx = coldCtx
	}
	// Track origins so visibility and final hydration retain the different
	// local and remote semantics.
	localKeys := make(map[core.RatingKey]bool)
	remoteKeys := make(map[core.RatingKey]bool)
	deferredLocal := false
	hydrateLocalLate := false
	// A caller ranking the candidate window itself reads its page in full
	// (core.SearchCandidates); a summary search shows rows as they are.
	cand := core.SearchCandidatesFrom(ctx)
	if cand == nil && core.SearchSummaryFacts(ctx) {
		cand = &core.SearchCandidates{Facts: core.VisibilityFacts}
	}
	// partial holds the library titles read as rows, with windowFacts: the
	// facts the visibility rules and the release gate decide by. The rest
	// waits for the titles that survive.
	// A deferred search (no rule or gate decides by a fact) reads none.
	partial := make(map[core.RatingKey]bool)
	var windowFacts core.TitleFacts
	if !unfiltered {
		windowFacts = c.policyFacts(c.visibilityFor(ctx))
	}
	// Episodes can use the same candidate projection as series. Keep the
	// season path when requested: an undated season needs aired counts to
	// establish its premiere before it can be ranked.
	deferEpisodes := cand != nil && !unfiltered && !core.SearchSummaryFacts(ctx) &&
		slices.Contains(types, core.TypeEpisode) && !slices.Contains(types, core.TypeSeason)
	if deferEpisodes {
		// Child rating policy inherits keywords only if the episode has none.
		windowFacts |= core.FactKeywords
	}
	sq := parseSearchQuery(query)
	tmdbLookupStarted := false
	finish := func(items []core.Title) ([]core.Title, error) {
		defer core.MeasureSearch(ctx, "catalog_finish")()
		doneVisibility := core.MeasureSearch(ctx, "catalog_policy")
		if !unfiltered {
			if !tmdbLookupStarted {
				c.checkExactSearchMovieHomeRelease(providerCtx, sq, items)
			}
			var remote []core.Title
			for _, item := range items {
				if !localKeys[item.Key] {
					remote = append(remote, item)
				}
			}
			remoteVisible := make(map[core.RatingKey]core.Title)
			for _, item := range c.FilterVisibility(ctx, remote) {
				remoteVisible[item.Key] = item
			}
			filtered := items[:0]
			mask := c.searchVisibilityMask(ctx, c.visibilityFor(ctx), items, localKeys)
			for i, item := range items {
				if localKeys[item.Key] {
					if mask[i/64]&(1<<(i%64)) != 0 {
						filtered = append(filtered, item)
					}
				} else if visible, ok := remoteVisible[item.Key]; ok {
					filtered = append(filtered, visible)
				}
			}
			items = filtered
		}
		doneVisibility()
		if year != 0 {
			var matching []core.Title
			for _, t := range items {
				if t.Year == year {
					matching = append(matching, t)
				}
			}
			if len(matching) > 0 {
				items = matching
			}
		}
		applySearchAffinity(ctx, items)
		sortTitlesForSearch(items)
		items = limitTitles(items, limit)
		if (deferredLocal || hydrateLocalLate) && cand != nil {
			// The caller's candidate window: library rows stay partial,
			// with the facts its policy and filters read.
			if err := c.finishCandidates(ctx, cand, items, partial, windowFacts, deferEpisodes); err != nil {
				return nil, err
			}
		} else if deferredLocal || hydrateLocalLate {
			// The page's library titles in full, read once in a batch and
			// cached as Get caches them, so the frontend's own reads of
			// these titles (visibility, playability, a show's seasons) hit
			// the cache instead of loading each one again.
			keys := make([]core.RatingKey, 0, len(items))
			for _, t := range items {
				if localKeys[t.Key] && (t.Type == core.TypeMovie || t.Type == core.TypeShow) {
					keys = append(keys, t.Key)
				}
			}
			if core.SearchListFacts(ctx) {
				// Shown as list items: the facts a list shows, not cached.
				loaded, err := c.searchListRows(ctx, keys)
				if err != nil {
					return nil, err
				}
				for i, t := range items {
					if full, ok := loaded[t.Key]; ok && localKeys[t.Key] {
						full.SearchScore = t.SearchScore
						full.SearchExactName = t.SearchExactName
						items[i] = full
					}
				}
			} else {
				loaded, err := c.readStoredBatch(ctx, keys)
				if err != nil {
					return nil, err
				}
				for i, t := range items {
					if st, ok := loaded[t.Key]; ok {
						full := st.t
						full.SearchScore = t.SearchScore
						full.SearchExactName = t.SearchExactName
						items[i] = full
					}
				}
			}
		}
		if deferredLocal {
			var remote []core.Title
			for _, t := range items {
				if remoteKeys[t.Key] {
					remote = append(remote, t)
				}
			}
			loadedRemote := c.reloadSummaries(ctx, remote)
			byRemote := make(map[core.RatingKey]core.Title, len(loadedRemote))
			for _, t := range loadedRemote {
				byRemote[t.Key] = t
			}
			for i, t := range items {
				if full, ok := byRemote[t.Key]; ok {
					full.SearchScore = t.SearchScore
					full.SearchExactName = t.SearchExactName
					items[i] = full
				}
			}
		}
		// Resolve effective orders for stored results after selecting and
		// hydrating the page. Provider hits can still be unopened summaries.
		var stored []core.Title
		var at []int
		for i, t := range items {
			if t.Type != core.TypeMovie && localKeys[t.Key] {
				stored = append(stored, t)
				at = append(at, i)
			}
		}
		doneProjection := core.MeasureSearch(ctx, "episode_order")
		err := c.ProjectEpisodeTitles(ctx, stored)
		doneProjection()
		if err != nil {
			return nil, err
		}
		for j, i := range at {
			items[i] = stored[j]
		}
		// Posters last, on the final page: ranking never sees them. A long-
		// tail hit whose poster is unknown is looked up under posterWait;
		// one that misses it shows Ether's generated poster this time.
		wait := posterWait
		if core.LocalResponse(ctx) || noReadWait(ctx) {
			wait = 0
		}
		c.FillPosters(ctx, items, func(t *core.Title) bool { return !localKeys[t.Key] && c.tailPosterUnknown(ctx, t) }, wait)
		return items, nil
	}
	wantMovie, wantTV, wantSeason, wantEpisode := true, true, false, false
	if len(types) > 0 {
		wantMovie, wantTV = false, false
		for _, t := range types {
			switch t {
			case core.TypeMovie:
				wantMovie = true
			case core.TypeShow:
				wantTV = true
			case core.TypeSeason:
				wantSeason = true
			case core.TypeEpisode:
				wantEpisode = true
			}
		}
	}
	seen := map[core.RatingKey]bool{}
	var out []core.Title
	add := func(ts []core.Title) {
		for _, t := range ts {
			if t.Adult || (!unfiltered && !t.IsReleased(c.now())) || t.Key == 0 || seen[t.Key] {
				continue
			}
			seen[t.Key] = true
			if t.SearchScore == 0 {
				t.SearchScore = scoreSearchText(sq, &t)
				if t.Type == core.TypeSeason || t.Type == core.TypeEpisode {
					t.SearchScore *= searchChildDiscount
				}
			}
			out = append(out, t)
		}
	}
	wanted := func(ts []core.Title) []core.Title {
		var filtered []core.Title
		for _, t := range ts {
			if (t.Type == core.TypeMovie && wantMovie) || (t.Type == core.TypeShow && wantTV) || (t.Type == core.TypeSeason && wantSeason) || (t.Type == core.TypeEpisode && wantEpisode) {
				filtered = append(filtered, t)
			}
		}
		return filtered
	}
	if core.ExplicitSearch(ctx) {
		if id := parseSearchTitleID(query); id.valid() {
			items, err := c.searchByTitleID(ctx, id, wantMovie, wantTV)
			if err != nil {
				return nil, err
			}
			for i := range items {
				items[i].SearchScore = 1
			}
			add(items)
			return finish(out)
		}
	}
	// Local first (instant, works offline). Movies and shows come from the
	// in-memory title index (search_titles.go); seasons and episodes, and
	// every type until the index's first build, from the literal match.
	var localErr error
	ix := c.searchIndex(ctx, !noReadWait(ctx))
	if ix == nil && c.searchIndexBuilding() {
		// Just after startup the index is still being built: the literal
		// match answers without franchises, aliases or spelling, so a
		// client that can ask again (core.WithSearchPending) does.
		core.SearchPendingFrom(ctx).Mark()
	}
	deferredLocal = year == 0 && !wantSeason && !wantEpisode && (unfiltered || (c.visibilityFor(ctx).Passive() && c.config().ReleaseMode != config.ModeDigital))
	// Mixed searches reserve separate root and child windows even before the
	// lexicon is published. Popular episode matches cannot crowd out a series.
	mixed := cand != nil && (wantMovie || wantTV) && (wantSeason || wantEpisode)
	if (ix != nil || mixed) && (wantMovie || wantTV) {
		var local []core.Title
		var err error
		var scores map[core.RatingKey]float64
		var exact map[core.RatingKey]string
		if ix != nil {
			doneLexicon := core.MeasureSearch(ctx, "title_lexicon")
			var keys []core.RatingKey
			keys, scores, exact = c.searchKeys(sq, wantMovie, wantTV, max(limit*3, 30), core.ScopedSearch(ctx))
			doneLexicon()
			local, err = c.searchCandidateRows(ctx, keys, unfiltered, cand != nil)
		} else {
			var roots []string
			if wantMovie {
				roots = append(roots, "'movie'")
			}
			if wantTV {
				roots = append(roots, "'show'")
			}
			local, err = c.searchLiteral(ctx, query, strings.Join(roots, ","), year, limit*2, unfiltered, false, true, !unfiltered, nil, false)
		}
		if err == nil {
			err = c.hydrateFacts(ctx, local, windowFacts)
		}
		if err != nil {
			localErr = err
		}
		hydrateLocalLate = true
		for i := range local {
			local[i].SearchScore = scores[local[i].Key]
			local[i].SearchExactName = exact[local[i].Key]
		}
		add(wanted(local))
		for _, item := range local {
			if seen[item.Key] {
				localKeys[item.Key] = true
				partial[item.Key] = true
			}
		}
	}
	if ix == nil || wantSeason || wantEpisode {
		types := []string{}
		if ix == nil && !mixed {
			types = append(types, "'movie'", "'show'")
		}
		if wantSeason {
			types = append(types, "'season'")
		}
		if wantEpisode {
			types = append(types, "'episode'")
		}
		if len(types) > 0 {
			// Deferred, or for a candidate search, the literal match reads
			// movies and shows as rows, as the title index's are read.
			rows := deferredLocal || (cand != nil && !unfiltered)
			var keys []core.RatingKey
			bounded := false
			if ix != nil && year == 0 {
				keys, bounded = ix.childShort.candidates(query, wantSeason, wantEpisode)
			}
			local, err := c.searchLiteral(ctx, query, strings.Join(types, ","), year, limit*2, unfiltered, ix == nil && !mixed && !deferEpisodes, deferredLocal || deferEpisodes, cand != nil && !unfiltered, keys, bounded)
			if err == nil && rows {
				hydrateLocalLate = true
				if deferEpisodes {
					// Read only the local policy facts and inherited rating.
					// Credits, numbering, and display metadata wait for the page.
					err = c.hydrateRows(ctx, local, factSet(windowFacts)|factEpisodeAirLoaded, false)
					if err == nil {
						err = c.hydrateShowPolicy(ctx, local)
					}
				} else {
					var roots []core.Title
					var at []int
					for i := range local {
						if local[i].Type == core.TypeMovie || local[i].Type == core.TypeShow {
							roots = append(roots, local[i])
							at = append(at, i)
						}
					}
					err = c.hydrateFacts(ctx, roots, windowFacts)
					for j, i := range at {
						local[i] = roots[j]
					}
				}
			}
			if err != nil && localErr == nil {
				localErr = err
			}
			add(wanted(local))
			for _, item := range local {
				if seen[item.Key] {
					localKeys[item.Key] = true
					if rows && (item.Type == core.TypeMovie || item.Type == core.TypeShow || deferEpisodes && item.Type == core.TypeEpisode) {
						partial[item.Key] = true
					}
				}
			}
		}
	}
	// The long tail (tail_index.go): every other title in TMDB's export,
	// from this node's own index. Hits are summaries, never stored; the
	// visibility pass treats them as remote. A title whose date is not
	// known yet is let through; a confirmed undated or future one is not,
	// as for library titles.
	// Tail hits rank under the outside margin (search_tail_merge.go); one
	// that is the exact title answers without waiting for TMDB.
	tailKeys := map[core.RatingKey]bool{}
	tailAnswered := false
	if wantMovie || wantTV {
		doneTail := core.MeasureSearch(ctx, "tail_lexicon")
		hits, scores := c.searchTail(sq, wantMovie, wantTV, max(limit*3, 30))
		doneTail()
		tail := make([]core.Title, 0, len(hits))
		for _, e := range hits {
			t := e.Title
			if seen[t.Key] || c.inLibrary(t.Key) || (!unfiltered && !e.DateUnknown && !t.IsReleased(c.now())) {
				continue
			}
			tail = append(tail, t)
			tailKeys[t.Key] = true
		}
		tailAnswered = tailAnswers(tail, scores)
		if len(tail) > 0 {
			if prefetch := c.posterPrefetch; prefetch != nil && !core.IsShortSearch(query) && !core.SearchLocalOnly(ctx) {
				prefetch(ctx, tail) // posters (L), overlapping the TMDB wait
			}
			out = mergeTailHits(out, tail, scores, limit)
			for _, t := range out {
				seen[t.Key] = true
			}
		}
	}
	// A missing or failing metadata service must not fail the request.
	// Context cancellation still aborts. A local query error is returned
	// only when there is nothing else to answer with.
	localAnswer := func() ([]core.Title, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if localErr != nil && len(out) == 0 {
			return nil, localErr
		}
		return finish(out)
	}
	// A one- or two-letter prefix answers from the mirror's indexes only:
	// asking TMDB on every keystroke is work the next one throws away.
	if (!wantMovie && !wantTV) || ((core.IsShortSearch(query) || core.SearchLocalOnly(ctx)) && !core.WantsSearchOffers(ctx)) {
		return localAnswer()
	}
	tmdbConfigured := c.TMDBConfigured()
	explicitTMDB := tmdbConfigured && boundedExplicitTMDB(ctx)
	tmdbReady := tmdbConfigured && !skipTMDB
	sources := c.sourceSearches(wantMovie, wantTV)
	if !tmdbReady && len(sources) == 0 {
		return localAnswer()
	}
	kinds := fmt.Sprintf("%t%t", wantMovie, wantTV)
	language := c.config().Language
	searchKey := fmt.Sprintf("search:%t:%s:%d:%d:%s:%q", tmdbReady, kinds, limit, year, language, query)
	for _, source := range sources {
		searchKey += "|" + string(source.ID())
	}
	fetchTMDB := func(ctx context.Context) ([]core.Title, error) {
		return c.fetchTitleSearch(ctx, query, wantMovie, wantTV, limit, 3)
	}
	var remote []core.Title
	if explicitTMDB && tmdbReady {
		wait := time.Duration(0)
		if !tailAnswered && !slices.ContainsFunc(out, func(t core.Title) bool { return t.SearchScore >= searchConfident }) {
			wait = explicitTMDBSearchWait
		}
		if wait > 0 || !core.SearchLocalOnly(ctx) {
			key := fmt.Sprintf("explicit-title:%s:%s:%q", kinds, language, strings.ToLower(query))
			remote, tmdbLookupStarted = c.cachedExplicitTMDBSearch(ctx, key, wait, func(work context.Context) ([]core.Title, error) {
				return c.fetchTitleSearch(work, query, wantMovie, wantTV, limit, 1)
			})
		}
	}
	if core.SearchLocalOnly(ctx) {
		if tmdbReady && !explicitTMDB {
			core.CollectSearchOffer(ctx, core.SearchOffer{
				ID: "metadata:tmdb", Kind: "metadata", Label: "More from TMDB",
				Find: func(work context.Context) ([]core.Title, error) {
					titles, err := fetchTMDB(work)
					if err != nil {
						return nil, err
					}
					c.rememberListSummaries(titles)
					return c.FilterVisibility(work, titles), nil
				},
			})
		}
		for _, source := range sources {
			core.CollectSearchOffer(ctx, core.SearchOffer{
				ID: "metadata:" + string(source.ID()), Kind: "metadata", Label: "More from the catalogue",
				Find: func(work context.Context) ([]core.Title, error) {
					hits := c.searchSourceRows(work, []core.MetadataSource{source}, core.MetadataSearch{Title: query, Year: year, Language: language}, wantMovie, wantTV, 12)
					return c.FilterVisibility(work, hits), work.Err()
				},
			})
		}
	}
	// Other providers retain their existing search path and cache. Keep
	// them separate so their response cannot delay the bounded TMDB result.
	if !core.SearchLocalOnly(ctx) && (tmdbReady && !explicitTMDB || len(sources) > 0) {
		if explicitTMDB {
			searchKey += ":sources"
		}
		fetch := func(ctx context.Context) (any, error) {
			var remote []core.Title
			var err error
			if tmdbReady && !explicitTMDB {
				remote, err = fetchTMDB(ctx)
			}
			remote = append(remote, c.searchSourceRows(ctx, sources, core.MetadataSearch{Title: query, Year: year, Language: language}, wantMovie, wantTV, min(max(limit, 20), 100))...)
			if len(remote) == 0 && err != nil {
				return nil, err
			}
			// Search hits are summaries in memory only: a title is stored when
			// someone opens it (Get), never because it matched a search.
			c.rememberListSummaries(remote)
			c.remoteSearches.put(searchKey, remote, c.now())
			return remote, nil
		}
		wait := searchRemoteWait
		switch {
		case explicitTMDB:
			wait = 0
		case core.ColdSearch(ctx) && len(out) > 0:
			wait = 0
		case tailAnswered || slices.ContainsFunc(out, func(t core.Title) bool { return t.SearchScore >= searchConfident }) || (!noReadWait(ctx) && c.hasExactPersonMatch(ctx, sq)):
			// The mirror holds the title or credited person the viewer typed:
			// answer now. TMDB still runs, detached, and what it finds answers the
			// next search (remoteSearches).
			wait = 0
		case len(out) >= limit:
			// The mirror already answers the search; take TMDB's results only if
			// they are immediate.
			wait = searchRemoteGrace
		}
		if noReadWait(providerCtx) || core.LocalResponse(providerCtx) {
			wait = 0
		} else if !tmdbReady && core.ExplicitSearch(ctx) && !explicitTMDB {
			wait = 0
			if len(out) == 0 {
				wait = coldSourceSearchWait
				providerCtx = coldCtx
			}
		}
		// A detached search that finished answers the next one: its hits are
		// summaries in memory, never stored, so the mirror cannot.
		providerHits, ok := c.remoteSearches.get(searchKey, c.now())
		if !ok {
			got, err := c.hydrateValue(providerCtx, searchKey, wait, fetch)
			if err != nil {
				if len(sources) > 0 && errors.Is(err, errHydrating) && c.refreshing(searchKey) {
					core.SearchPendingFrom(ctx).Mark()
				}
			} else {
				providerHits, _ = got.([]core.Title)
			}
		}
		remote = append(remote, providerHits...)
	}
	if len(remote) == 0 || ctx.Err() != nil {
		return localAnswer()
	}

	// Reload so callers get hydrated/genres-preserved rows, in one
	// batch rather than a read per result.
	loaded := c.reloadSummaries
	if deferredLocal {
		loaded = c.reloadSearchRows
	}
	for _, t := range loaded(ctx, remote) {
		if t.SearchScore = scoreSearchText(sq, &t); t.SearchScore == 0 {
			// TMDB matched a name the catalogue does not hold.
			t.SearchScore = searchRemoteOnly + popularityPrior(t.Popularity, t.VoteCount)
		}
		if !c.inLibrary(t.Key) {
			t.SearchScore = outsideScore(t.SearchScore)
		}
		if tailKeys[t.Key] {
			// TMDB's summary of a tail hit: its display title, date,
			// poster and votes replace the export's name alone.
			if i := slices.IndexFunc(out, func(o core.Title) bool { return o.Key == t.Key }); i >= 0 {
				t.SearchScore = max(t.SearchScore, out[i].SearchScore)
				out[i] = t
			}
			continue
		}
		wasSeen := seen[t.Key]
		add([]core.Title{t})
		if deferredLocal && !wasSeen && seen[t.Key] {
			remoteKeys[t.Key] = true
		}
	}
	return finish(out)
}

func (c *Catalog) queryTitlesUnfiltered(ctx context.Context, q string, args ...any) ([]core.Title, error) {
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Title
	for rows.Next() {
		st, err := scanTitle(rows)
		if err != nil {
			return nil, err
		}
		if !st.t.Adult {
			out = append(out, st.t)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := c.hydrateSlice(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// sortTitlesForSearch orders search results best match first (SearchScore,
// see search_titles.go), then most popular.
func sortTitlesForSearch(items []core.Title) {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].SearchScore != items[j].SearchScore {
			return items[i].SearchScore > items[j].SearchScore
		}
		if items[i].Popularity != items[j].Popularity {
			return items[i].Popularity > items[j].Popularity
		}
		return items[i].Key < items[j].Key
	})
}

// searchLiteral is the literal title match over types (a quoted SQL list):
// the most popular titles whose name holds query. Without the title index
// (walk) a dense movie and show term is read from the popularity index.
func (c *Catalog) searchLiteral(ctx context.Context, query, types string, year, n int, unfiltered, walk, deferFacts, partial bool, keys []core.RatingKey, bounded bool) ([]core.Title, error) {
	defer core.MeasureSearch(ctx, "child_sql")()
	if bounded && len(keys) == 0 {
		return nil, nil
	}
	if walk && year == 0 {
		if keys, ok, err := c.searchByPopularity(ctx, query, n, unfiltered); err == nil && ok {
			if deferFacts {
				return c.searchCandidateRows(ctx, keys, unfiltered, partial)
			}
			return c.searchCandidates(ctx, keys, unfiltered, partial)
		}
	}
	adult := ""
	if unfiltered {
		adult = "adult=0 AND "
	}
	// With the rank built, movies and shows order by its popularity
	// snapshot, as the popularity walk does.
	pop := "popularity"
	if walk && c.rankReady.Load() {
		pop = "COALESCE((SELECT -r.rk FROM catalog_rank r WHERE r.key=catalog_titles.key), popularity)"
	}
	gateWhere := ""
	var gateArgs []any
	if !unfiltered {
		if gc, ga := c.searchGateConds(ctx, "catalog_titles"); gc != "" {
			gateWhere = " AND " + gc
			gateArgs = ga
		}
	}
	var q string
	var args []any
	memoRatings := deferFacts && !unfiltered && reqmemo.Active(ctx)
	columns := titleCols
	if memoRatings {
		columns += ", " + storedEnforcementSQL("catalog_titles") + " AS _stored_enforcement"
	}
	folded := c.pgSearchReady.Load() && !store.IsASCII(query)
	if store.DialectOf(c.db) == store.Postgres && !bounded && postgresTitleHasTrigrams(query, folded) {
		q, args = searchLiteralPostgresQuery(query, types, adult, pop, gateWhere, gateArgs, year, n, memoRatings, folded)
	} else {
		match, matchArgs := c.titleMatch("", query)
		if bounded {
			match = "catalog_titles.key IN (" + placeholders(len(keys)) + ") AND " + match
			keyArgs := make([]any, 0, len(keys)+len(matchArgs))
			for _, key := range keys {
				keyArgs = append(keyArgs, int64(key))
			}
			args = append(keyArgs, matchArgs...)
		} else {
			args = matchArgs
		}
		table := "catalog_titles"
		if store.DialectOf(c.db) == store.SQLite && (bounded || sqliteTrigramMatch(query)) {
			// Drive this lookup from the matched rowids. A type index
			// otherwise lets SQLite walk every episode to test membership.
			table += " NOT INDEXED"
		}
		q = `SELECT ` + columns + ` FROM ` + table + ` WHERE ` + adult + `type IN (` + types + `) AND ` + match + gateWhere + ` ORDER BY CASE WHEN ?>0 AND year=? THEN 0 ELSE 1 END, ` + pop + ` DESC, key ASC LIMIT ?`
		args = append(args, gateArgs...)
		args = append(args, year, year, n)
	}
	if deferFacts {
		return c.querySearchRows(ctx, unfiltered, partial, memoRatings, q, args...)
	}
	if unfiltered {
		return c.queryTitlesUnfiltered(ctx, q, args...)
	}
	if core.SearchSummaryFacts(ctx) && core.SearchCandidatesFrom(ctx) != nil {
		// Card and hint searches need episode ancestry and policy facts,
		// but do not render credits, trailers or alternative titles.
		ctx = context.WithValue(ctx, listDisplayFactsKey{}, factsVisibility)
	}
	return c.queryTitlesRows(ctx, false, partial, q, args...)
}

// searchLiteralPostgresQuery splits primary title matching from alternative-title
// matching into a UNION of two bounded top-N legs so PostgreSQL uses its
// pg_trgm BitmapOr plan on catalog_titles and catalog_alt_titles_title_trgm
// without scanning catalog_titles or fetching matching heap blocks twice.
func searchLiteralPostgresQuery(query, types, adult, pop, gateWhere string, gateArgs []any, year, n int, memoRatings, folded bool) (string, []any) {
	primary, alternate, primaryArgs, alternateArgs := postgresTitlePredicates("", query, folded)
	legs := []struct {
		cond string
		args []any
	}{
		{
			cond: primary,
			args: primaryArgs,
		},
		{
			cond: `catalog_titles.key IN (SELECT a.key FROM catalog_alt_titles a WHERE ` + alternate + `)`,
			args: alternateArgs,
		},
	}
	parts := make([]string, 0, len(legs))
	args := make([]any, 0, len(legs)*(2+len(gateArgs)+3)+3)
	for _, leg := range legs {
		parts = append(parts, `(SELECT `+titleCols+`, `+pop+` AS _search_pop FROM catalog_titles WHERE `+adult+`type IN (`+types+`) AND `+leg.cond+gateWhere+` ORDER BY CASE WHEN ?>0 AND year=? THEN 0 ELSE 1 END, `+pop+` DESC, key ASC LIMIT ?)`)
		args = append(args, leg.args...)
		args = append(args, gateArgs...)
		args = append(args, year, year, n)
	}
	columns := titleCols
	if memoRatings {
		columns += ", " + storedEnforcementSQL("catalog_titles")
	}
	q := `SELECT ` + columns + ` FROM (` + strings.Join(parts, ` UNION `) + `) catalog_titles ORDER BY CASE WHEN ?>0 AND year=? THEN 0 ELSE 1 END, _search_pop DESC, key ASC LIMIT ?`
	args = append(args, year, year, n)
	return q, args
}

// List returns curated and trending rows from a configured metadata source.
func (c *Catalog) List(ctx context.Context, list string, t core.MediaType, limit int) ([]core.Title, error) {
	return c.list(ctx, list, t, limit, false)
}

// BuildList gives model workers a bounded chance to use a newly refreshed
// chart. The chart fill owns its deadline and can finish after a worker moves on.
func (c *Catalog) BuildList(ctx context.Context, list string, t core.MediaType, limit int) ([]core.Title, error) {
	return c.list(ctx, list, t, limit, true)
}

func (c *Catalog) list(ctx context.Context, list string, t core.MediaType, limit int, build bool) ([]core.Title, error) {
	if limit <= 0 {
		limit = 20
	}
	tmdbReady := c.TMDBConfigured()
	if tmdbReady && (list == "trending_day" || list == "trending_week") {
		return c.readTrendingList(ctx, list, t, limit, build)
	}
	cacheKey := fmt.Sprint(tmdbReady, core.CatalogCandidates(ctx)) + list + "|" + string(t) + "|" + strconv.Itoa(limit) + fmt.Sprint("|viewer:", core.CatalogViewerID(ctx), "|revision:", c.ViewerRulesRevision(&core.User{ID: core.CatalogViewerID(ctx)}))
	var sources []core.MetadataSource
	if !tmdbReady {
		sources = c.metadataListSources(list, t)
		if len(sources) == 0 {
			return nil, nil
		}
		for _, source := range sources {
			cacheKey += "|" + string(source.ID())
		}
	}
	c.listMu.Lock()
	var staleItems []core.Title
	if e, ok := c.listCache[cacheKey]; ok {
		if c.now().Before(e.expires) {
			items := append([]core.Title(nil), e.items...)
			c.listMu.Unlock()
			return c.releasedTitles(ctx, c.FilterVisibility(ctx, items)), nil
		}
		if len(e.items) > 0 {
			staleItems = append([]core.Title(nil), e.items...)
		}
	}
	c.listMu.Unlock()
	refreshKey := "list-refresh:" + cacheKey
	if (core.LocalResponse(ctx) || noReadWait(ctx)) && len(staleItems) > 0 {
		if !c.refreshMissed(refreshKey) {
			bgCtx := core.WithoutLocalResponse(WithReadWaitBudget(ctx, hydrateBudget))
			_ = c.hydrate(bgCtx, refreshKey, 0, func(ctx context.Context) error {
				_, err := c.refreshCachedList(ctx, cacheKey, tmdbReady, sources, list, t, limit)
				return err
			})
		}
		return limitTitles(c.releasedTitles(ctx, c.FilterVisibility(ctx, staleItems)), limit), nil
	}
	if noReadWait(ctx) && len(staleItems) == 0 {
		if !c.refreshMissed(refreshKey) {
			bgCtx := core.WithoutLocalResponse(WithReadWaitBudget(ctx, hydrateBudget))
			_ = c.hydrate(bgCtx, refreshKey, 0, func(ctx context.Context) error {
				_, err := c.refreshCachedList(ctx, cacheKey, tmdbReady, sources, list, t, limit)
				return err
			})
		}
		return nil, nil
	}
	out, err := c.refreshCachedList(ctx, cacheKey, tmdbReady, sources, list, t, limit)
	if (err != nil || len(out) == 0) && len(staleItems) > 0 {
		retryTTL := min(c.listTTL, 5*time.Minute)
		c.listMu.Lock()
		if cur, ok := c.listCache[cacheKey]; !ok || len(cur.items) == 0 {
			c.listCache[cacheKey] = listEntry{items: append([]core.Title(nil), staleItems...), expires: c.now().Add(retryTTL)}
		} else {
			cur.expires = c.now().Add(retryTTL)
			c.listCache[cacheKey] = cur
		}
		c.listMu.Unlock()
		return limitTitles(c.releasedTitles(ctx, c.FilterVisibility(ctx, staleItems)), limit), nil
	}
	return out, err
}

func (c *Catalog) refreshCachedList(ctx context.Context, cacheKey string, tmdbReady bool, sources []core.MetadataSource, list string, t core.MediaType, limit int) ([]core.Title, error) {
	storeResult := func(items []core.Title) []core.Title {
		c.listMu.Lock()
		prev, hasPrev := c.listCache[cacheKey]
		if len(items) == 0 && hasPrev && len(prev.items) > 0 {
			prev.expires = c.now().Add(min(c.listTTL, 5*time.Minute))
			c.listCache[cacheKey] = prev
			kept := append([]core.Title(nil), prev.items...)
			c.listMu.Unlock()
			return limitTitles(c.releasedTitles(ctx, c.FilterVisibility(ctx, kept)), limit)
		}
		c.listCache[cacheKey] = listEntry{items: append([]core.Title(nil), items...), expires: c.now().Add(c.listTTL)}
		c.listMu.Unlock()
		return items
	}
	if !tmdbReady {
		items, err := c.sourceListRows(ctx, sources, list, t, limit)
		if err != nil || len(items) == 0 {
			return nil, err
		}
		items = limitTitles(c.releasedTitles(ctx, c.FilterVisibility(ctx, items)), limit)
		c.rememberListSummaries(items)
		return storeResult(items), nil
	}
	items, err := c.fetchList(ctx, list, t, limit)
	if errors.Is(err, tmdb.ErrNoKey) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := c.mirrorListSummaries(ctx, "list:"+cacheKey, items, false); err != nil {
		return nil, err
	}
	// Hydrate the list together: the facet queries are already batch-aware.
	keys := make([]core.RatingKey, 0, len(items))
	for _, it := range items {
		keys = append(keys, it.Key)
	}
	hydrated, loadErr := c.titlesByKeys(ctx, keys)
	byKey := make(map[core.RatingKey]core.Title, len(hydrated))
	for _, t := range hydrated {
		byKey[t.Key] = t
	}
	out := make([]core.Title, 0, len(items))
	for _, it := range items {
		if t, ok := byKey[it.Key]; ok {
			out = append(out, t)
		} else if loadErr != nil {
			if st, err := c.loadByKey(ctx, it.Key); err == nil {
				out = append(out, st.t)
			} else {
				out = append(out, it)
			}
		} else {
			out = append(out, it)
		}
	}
	out = limitTitles(c.releasedTitles(ctx, out), limit)
	return storeResult(out), nil
}

func (c *Catalog) fetchList(ctx context.Context, list string, t core.MediaType, limit int) ([]core.Title, error) {
	pages := (limit + 19) / 20
	if pages < 1 {
		pages = 1
	}
	maxPages := 5
	if list == "trending_day" || list == "trending_week" {
		maxPages = trendPoolSize / 20
	}
	if pages > maxPages {
		pages = maxPages
	}
	collectMovies := func(fn func(page int) (*tmdb.Paged[tmdb.Movie], error)) ([]core.Title, error) {
		var out []core.Title
		for p := 1; p <= pages; p++ {
			res, err := fn(p)
			if err != nil {
				return out, err
			}
			for _, m := range res.Results {
				out = append(out, c.movieToTitle(ctx, m))
			}
			if p >= res.TotalPages || len(out) >= limit {
				break
			}
		}
		return out, nil
	}
	collectTV := func(fn func(page int) (*tmdb.Paged[tmdb.TVShow], error)) ([]core.Title, error) {
		var out []core.Title
		for p := 1; p <= pages; p++ {
			res, err := fn(p)
			if err != nil {
				return out, err
			}
			for _, s := range res.Results {
				out = append(out, c.tvToTitle(ctx, s))
			}
			if p >= res.TotalPages || len(out) >= limit {
				break
			}
		}
		return out, nil
	}
	switch list {
	case "trending_day", "trending_week":
		window := "week"
		if list == "trending_day" {
			window = "day"
		}
		switch t {
		case core.TypeMovie:
			return collectMovies(func(p int) (*tmdb.Paged[tmdb.Movie], error) { return c.tmdb().TrendingMovies(ctx, window, p) })
		case core.TypeShow:
			return collectTV(func(p int) (*tmdb.Paged[tmdb.TVShow], error) { return c.tmdb().TrendingTV(ctx, window, p) })
		default:
			var out []core.Title
			for p := 1; p <= pages; p++ {
				res, err := c.tmdb().TrendingAll(ctx, window, p)
				if err != nil {
					return out, err
				}
				for _, r := range res.Results {
					if r.MediaType == "movie" {
						out = append(out, c.movieToTitle(ctx, r.AsMovie()))
					} else if r.MediaType == "tv" {
						out = append(out, c.tvToTitle(ctx, r.AsTV()))
					}
				}
				if p >= res.TotalPages || len(out) >= limit {
					break
				}
			}
			return out, nil
		}
	case "popular", "top_rated", "now_playing", "upcoming", "airing_today", "on_the_air":
		if t == core.TypeShow {
			l := list
			if l == "now_playing" {
				l = "airing_today"
			}
			if l == "upcoming" {
				l = "on_the_air"
			}
			return collectTV(func(p int) (*tmdb.Paged[tmdb.TVShow], error) { return c.tmdb().TVList(ctx, l, p) })
		}
		l := list
		if l == "airing_today" || l == "on_the_air" {
			l = "now_playing"
		}
		return collectMovies(func(p int) (*tmdb.Paged[tmdb.Movie], error) { return c.tmdb().MovieList(ctx, l, p) })
	default:
		return nil, fmt.Errorf("catalog: unknown list %q", list)
	}
}

// Similar returns TMDB recommendations ∪ similar (recommendations first).
func (c *Catalog) Similar(ctx context.Context, key core.RatingKey, limit int) ([]core.Title, error) {
	if limit <= 0 {
		limit = 20
	}
	items, err := c.similarCached(ctx, key, limit, 0)
	return copySummaryTitles(items), err
}

// BuildSimilar lets background recommendation builders warm and use the same
// candidate pool that feeds client requests.
func (c *Catalog) BuildSimilar(ctx context.Context, key core.RatingKey, limit int) ([]core.Title, error) {
	if limit <= 0 {
		limit = 20
	}
	return c.similarCached(ctx, key, limit, hydrateBudget)
}

func (c *Catalog) similarCached(ctx context.Context, key core.RatingKey, limit int, wait time.Duration) ([]core.Title, error) {
	switch key.Kind() {
	case core.KindSeason, core.KindEpisode:
		key = core.ShowKey(key.TMDB())
	case core.KindMovie, core.KindShow:
	default:
		return nil, fmt.Errorf("%w: key %s", core.ErrNotFound, key)
	}
	if !c.TMDBConfigured() {
		return []core.Title{}, nil
	}
	cacheKey := "similar:" + key.String()
	c.listMu.Lock()
	cached, ok := c.similarCache[key]
	c.listMu.Unlock()
	if (!ok || !c.now().Before(cached.expires)) && !c.refreshMissed(cacheKey) {
		items, err := c.hydrateValue(ctx, cacheKey, wait, func(bg context.Context) (any, error) {
			items, err := c.fetchSimilar(core.WithoutCatalogViewer(bg), key)
			if err != nil {
				return nil, err
			}
			c.listMu.Lock()
			if c.similarCache == nil || len(c.similarCache) >= listMirrorMax {
				c.similarCache = make(map[core.RatingKey]listEntry)
			}
			c.similarCache[key] = listEntry{items: items, expires: c.now().Add(c.listTTL)}
			c.listMu.Unlock()
			return items, nil
		})
		if err == nil {
			cached.items, _ = items.([]core.Title)
		} else if wait > 0 && !ok {
			return nil, err
		}
	}
	if !ok && wait == 0 {
		// Detail hydration already stores the provider's recommendations.
		// Use them while the combined recommendation and similar list warms.
		items, _, err := c.CrowdRecommendations(ctx, key, 1, false)
		if err != nil {
			return nil, err
		}
		cached.items = items
	}
	return limitTitles(c.releasedTitles(ctx, cached.items), limit), nil
}

func copySummaryTitles(items []core.Title) []core.Title {
	if items == nil {
		return nil
	}
	out := make([]core.Title, len(items))
	for i := range items {
		t := items[i]
		t.Genres = slices.Clone(t.Genres)
		t.Keywords = slices.Clone(t.Keywords)
		t.AlternativeTitles = slices.Clone(t.AlternativeTitles)
		t.ShowAlternativeTitles = slices.Clone(t.ShowAlternativeTitles)
		t.Studios = slices.Clone(t.Studios)
		t.Countries = slices.Clone(t.Countries)
		t.Cast = slices.Clone(t.Cast)
		t.Directors = slices.Clone(t.Directors)
		t.Writers = slices.Clone(t.Writers)
		t.Crew = slices.Clone(t.Crew)
		out[i] = t
	}
	return out
}

func (c *Catalog) fetchSimilar(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	id := key.TMDB()
	var out []core.Title
	seen := map[core.RatingKey]bool{key: true}
	add := func(ts []core.Title) {
		for _, t := range ts {
			if !seen[t.Key] {
				seen[t.Key] = true
				out = append(out, t)
			}
		}
	}
	switch key.Kind() {
	case core.KindMovie:
		if res, err := c.tmdb().MovieRecommendations(ctx, id, 1); err == nil {
			for _, m := range res.Results {
				add([]core.Title{c.movieToTitle(ctx, m)})
			}
		} else if res2, err2 := c.tmdb().MovieSimilar(ctx, id, 1); err2 != nil {
			return nil, err
		} else {
			for _, m := range res2.Results {
				add([]core.Title{c.movieToTitle(ctx, m)})
			}
			break
		}
		if res, err := c.tmdb().MovieSimilar(ctx, id, 1); err == nil {
			for _, m := range res.Results {
				add([]core.Title{c.movieToTitle(ctx, m)})
			}
		}
	case core.KindShow:
		if res, err := c.tmdb().TVRecommendations(ctx, id, 1); err == nil {
			for _, s := range res.Results {
				add([]core.Title{c.tvToTitle(ctx, s)})
			}
		} else if res2, err2 := c.tmdb().TVSimilar(ctx, id, 1); err2 != nil {
			return nil, err
		} else {
			for _, s := range res2.Results {
				add([]core.Title{c.tvToTitle(ctx, s)})
			}
			break
		}
		if res, err := c.tmdb().TVSimilar(ctx, id, 1); err == nil {
			for _, s := range res.Results {
				add([]core.Title{c.tvToTitle(ctx, s)})
			}
		}
	default:
		return nil, fmt.Errorf("%w: key %s", core.ErrNotFound, key)
	}
	if err := c.mirrorListSummaries(ctx, "similar:"+key.String(), out, false); err != nil {
		return nil, err
	}
	return c.reloadSummaries(ctx, out), nil
}

// Collection returns a TMDB franchise and its parts sorted by release date.
func (c *Catalog) Collection(ctx context.Context, tmdbCollection int64) (string, []core.Title, error) {
	type collectionResult struct {
		name  string
		items []core.Title
	}
	r, err := reqmemo.Do(ctx, fmt.Sprintf("catalog:collection:%p:%d", c, tmdbCollection), func() (collectionResult, error) {
		name, items, err := c.collection(ctx, tmdbCollection)
		return collectionResult{name, items}, err
	})
	return r.name, copySummaryTitles(r.items), err
}

func (c *Catalog) collection(ctx context.Context, tmdbCollection int64) (string, []core.Title, error) {
	if tmdbCollection <= 0 {
		return "", nil, core.ErrNotFound
	}
	// A franchise the mirror holds is served from it; TMDB refreshes it
	// behind the read at most once a day (new parts land in the mirror for
	// the next read). A franchise page never waits on TMDB or writes on the
	// request, except for one the mirror has no parts of yet.
	var name string
	var fetchedAt int64
	_ = c.db.QueryRowContext(ctx, `SELECT name, fetched_at FROM catalog_collections WHERE tmdb_id=?`, tmdbCollection).Scan(&name, &fetchedAt)
	items, err := c.queryTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE collection_id=? AND type='movie' ORDER BY released_ts ASC`, tmdbCollection)
	if err != nil {
		return "", nil, err
	}
	if len(items) > 0 {
		if c.TMDBConfigured() && c.now().Sub(time.Unix(fetchedAt, 0)) > collectionRefreshAfter {
			_ = c.hydrate(ctx, fmt.Sprintf("collection-refresh:%d", tmdbCollection), 0, func(ctx context.Context) error {
				_, _, err := c.fetchCollection(ctx, tmdbCollection)
				return err
			})
		}
		if name == "" {
			name = items[0].CollectionName
		}
		return name, c.releasedTitles(ctx, items), nil
	}
	if c.TMDBConfigured() {
		if !core.LocalResponse(ctx) {
			return c.fetchCollection(ctx, tmdbCollection)
		}
		refreshKey := fmt.Sprintf("collection-refresh:%d", tmdbCollection)
		if !c.refreshMissed(refreshKey) {
			_ = c.hydrate(ctx, refreshKey, 0, func(bg context.Context) error {
				_, _, err := c.fetchCollection(bg, tmdbCollection)
				return err
			})
		}
	}
	return "", nil, core.ErrNotFound
}

// collectionRefreshAfter spaces a mirrored franchise's TMDB refreshes.
const collectionRefreshAfter = 24 * time.Hour

// fetchCollection reads a franchise from TMDB and mirrors its parts.
func (c *Catalog) fetchCollection(ctx context.Context, tmdbCollection int64) (string, []core.Title, error) {
	d, err := c.tmdb().CollectionDetails(ctx, tmdbCollection)
	if err != nil {
		if isNotFound(err) {
			return "", nil, err
		}
		return "", nil, core.ErrNotFound
	}
	c.saveCollection(ctx, d.ID, d.Name, d.Overview, d.PosterPath, d.BackdropPath)
	var items []core.Title
	for _, m := range d.Parts {
		t := c.movieToTitle(ctx, m)
		t.CollectionID = d.ID
		t.CollectionName = d.Name
		items = append(items, t)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Released.Before(items[j].Released) })
	if err := c.mirrorListSummaries(ctx, fmt.Sprintf("collection:%d", tmdbCollection), items, false); err != nil {
		return d.Name, nil, err
	}
	out := c.reloadSummaries(ctx, items)
	return d.Name, c.releasedTitles(ctx, out), nil
}

func isNotFound(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "not found") || err == core.ErrNotFound)
}

// LocalExternalKey resolves an IMDb or TVDB ID from the local mirror without
// calling TMDB, including resolving an episode IMDb ID to its parent show key.
func (c *Catalog) LocalExternalKey(ctx context.Context, imdbID string, tvdbID int64, typ core.MediaType) core.RatingKey {
	imdbID = strings.TrimSpace(imdbID)
	if imdbID != "" {
		var k int64
		var err error
		switch typ {
		case core.TypeMovie, core.TypeShow:
			err = c.db.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE imdb=? AND type=? LIMIT 1`, imdbID, string(typ)).Scan(&k)
		default:
			err = c.db.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE imdb=? AND type IN ('movie','show') ORDER BY popularity DESC LIMIT 1`, imdbID).Scan(&k)
		}
		if err == nil && k != 0 {
			return core.RatingKey(k)
		}
		if typ == core.TypeShow || typ == "" {
			if err = c.db.QueryRowContext(ctx, `SELECT show_key FROM catalog_titles WHERE imdb=? AND type='episode' AND show_key<>0 LIMIT 1`, imdbID).Scan(&k); err == nil && k != 0 {
				return core.RatingKey(k)
			}
		}
	}
	if tvdbID > 0 {
		var k int64
		var err error
		switch typ {
		case core.TypeMovie, core.TypeShow:
			err = c.db.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE tvdb=? AND type=? LIMIT 1`, tvdbID, string(typ)).Scan(&k)
		default:
			err = c.db.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE tvdb=? AND type IN ('movie','show') ORDER BY CASE type WHEN 'show' THEN 0 ELSE 1 END, popularity DESC LIMIT 1`, tvdbID).Scan(&k)
		}
		if err == nil && k != 0 {
			return core.RatingKey(k)
		}
	}
	return 0
}

// KeysByProviderID resolves one external provider id ("tmdb", "imdb", "tvdb",
// case-insensitive) to candidate rating keys through the catalogue's external-id
// indexes only. It never calls TMDB: a request path (a watch-sync sweep can ask
// for hundreds of ids) must not wait on the network, and a title with no local
// row is not on this server anyway. types restricts
// the media types considered; empty allows movie, show, season, and episode.
// Unknown providers or malformed ids return nil, nil.
func (c *Catalog) KeysByProviderID(ctx context.Context, source, id string, types []core.MediaType) ([]core.RatingKey, error) {
	if c == nil || c.db == nil {
		return nil, nil
	}
	source = strings.ToLower(strings.TrimSpace(source))
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, nil
	}
	allowed := normalizeProviderMediaTypes(types)
	if len(allowed) == 0 {
		return nil, nil
	}
	switch source {
	case "tmdb":
		n, ok := parseProviderInt(id)
		if !ok {
			return nil, nil
		}
		return c.localKeysByProviderCol(ctx, "tmdb_id", n, allowed)
	case "imdb":
		id = strings.ToLower(id)
		if !validProviderIMDbID(id) {
			return nil, nil
		}
		return c.localKeysByProviderCol(ctx, "imdb", id, allowed)
	case "tvdb":
		n, ok := parseProviderInt(id)
		if !ok {
			return nil, nil
		}
		return c.localKeysByProviderCol(ctx, "tvdb", n, allowed)
	default:
		return nil, nil
	}
}

func normalizeProviderMediaTypes(types []core.MediaType) []core.MediaType {
	if len(types) == 0 {
		return []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode}
	}
	out := make([]core.MediaType, 0, len(types))
	for _, mt := range types {
		switch mt {
		case core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode:
			if !slices.Contains(out, mt) {
				out = append(out, mt)
			}
		}
	}
	return out
}

func parseProviderInt(raw string) (int64, bool) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 || n >= 1_000_000_000_000_000 || strconv.FormatInt(n, 10) != raw {
		return 0, false
	}
	return n, true
}

func validProviderIMDbID(id string) bool {
	if len(id) < 3 || len(id) > 20 || !strings.HasPrefix(id, "tt") {
		return false
	}
	raw := id[2:]
	if strings.ContainsAny(raw, "+- /") {
		return false
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	return err == nil && n > 0
}

func (c *Catalog) localKeysByProviderCol(ctx context.Context, col string, val any, allowed []core.MediaType) ([]core.RatingKey, error) {
	args := make([]any, 0, 1+len(allowed))
	args = append(args, val)
	for _, mt := range allowed {
		args = append(args, string(mt))
	}
	rows, err := c.db.QueryContext(ctx, `SELECT key FROM catalog_titles WHERE `+col+`=? AND type IN (`+placeholders(len(allowed))+`) ORDER BY key ASC LIMIT ?`, append(args, core.ProviderCandidateLimit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		if k != 0 {
			keys = append(keys, core.RatingKey(k))
		}
	}
	return keys, rows.Err()
}

// ByExternalID looks up by imdb ("tt123") or tvdb id.
func (c *Catalog) ByExternalID(ctx context.Context, source, id string) (*core.Title, error) {
	return c.byExternalID(ctx, source, id, "", false)
}

// ByExternalIDForType looks up an external ID restricted to typ ("movie",
// "show", or "episode"), avoiding cross-type integer ID collisions on TVDB and
// allowing stored non-adult titles even when gated on browse shelves.
func (c *Catalog) ByExternalIDForType(ctx context.Context, source, id string, typ core.MediaType) (*core.Title, error) {
	return c.byExternalID(ctx, source, id, typ, true)
}

func (c *Catalog) getOrStored(ctx context.Context, key core.RatingKey, allowUnfiltered bool) (*core.Title, error) {
	t, err := c.Get(ctx, key)
	if err != nil && allowUnfiltered {
		if st, serr := c.loadByKey(ctx, key); serr == nil && st != nil && !st.t.Adult {
			return &st.t, nil
		}
	}
	return t, err
}

func (c *Catalog) byExternalID(ctx context.Context, source, id string, typ core.MediaType, allowUnfiltered bool) (*core.Title, error) {
	source = strings.ToLower(strings.TrimSpace(source))
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, core.ErrNotFound
	}
	queryFn := c.queryTitles
	if allowUnfiltered {
		queryFn = c.queryTitlesUnfiltered
	}
	// Local first.
	var items []core.Title
	var err error
	switch source {
	case "imdb", "imdb_id":
		if typ == core.TypeMovie || typ == core.TypeShow || typ == core.TypeEpisode {
			items, err = queryFn(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE imdb=? AND type=? LIMIT 1`, id, string(typ))
		} else {
			items, err = queryFn(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE imdb=? AND type IN ('movie','show','episode') ORDER BY CASE type WHEN 'episode' THEN 1 ELSE 0 END LIMIT 1`, id)
		}
	case "tvdb", "tvdb_id":
		n, perr := strconv.ParseInt(id, 10, 64)
		if perr != nil {
			return nil, fmt.Errorf("catalog: tvdb id %q: %w", id, perr)
		}
		if typ == core.TypeMovie || typ == core.TypeShow || typ == core.TypeEpisode {
			items, err = queryFn(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE tvdb=? AND type=? LIMIT 1`, n, string(typ))
		} else {
			items, err = queryFn(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE tvdb=? AND type IN ('movie','show') ORDER BY CASE type WHEN 'show' THEN 0 ELSE 1 END LIMIT 1`, n)
		}
	default:
		return nil, fmt.Errorf("catalog: unsupported external source %q", source)
	}
	if err != nil {
		return nil, err
	}
	if len(items) > 0 {
		// Return the detail-enriched version.
		return c.getOrStored(ctx, items[0].Key, allowUnfiltered)
	}
	fromSource, sourceErr := c.findSourceExternal(ctx, externalMetadataIDs(source, id), typ, allowUnfiltered)
	if !errors.Is(sourceErr, core.ErrNotFound) || !c.TMDBConfigured() {
		return fromSource, sourceErr
	}
	found, err := c.tmdb().FindByExternalID(ctx, source, id)
	if err != nil {
		return nil, err
	}
	pickMovie := func() (*core.Title, bool, error) {
		if len(found.MovieResults) == 0 {
			return nil, false, nil
		}
		t := c.movieToTitle(ctx, found.MovieResults[0])
		if err := c.upsertSummaries(ctx, []core.Title{t}, false); err != nil {
			return nil, true, err
		}
		res, err := c.getOrStored(ctx, t.Key, allowUnfiltered)
		return res, true, err
	}
	pickTV := func() (*core.Title, bool, error) {
		if len(found.TVResults) == 0 {
			return nil, false, nil
		}
		t := c.tvToTitle(ctx, found.TVResults[0])
		if err := c.upsertSummaries(ctx, []core.Title{t}, false); err != nil {
			return nil, true, err
		}
		res, err := c.getOrStored(ctx, t.Key, allowUnfiltered)
		return res, true, err
	}
	pickEpisode := func() (*core.Title, bool, error) {
		for _, e := range found.TVEpisodeResults {
			if e.ShowID != 0 && episodeKeyFits(e.SeasonNumber, e.EpisodeNumber) {
				res, err := c.getOrStored(ctx, core.EpisodeKey(e.ShowID, e.SeasonNumber, e.EpisodeNumber), allowUnfiltered)
				return res, true, err
			}
		}
		return nil, false, nil
	}
	switch typ {
	case core.TypeMovie:
		if res, ok, err := pickMovie(); ok {
			return res, err
		}
		return nil, core.ErrNotFound
	case core.TypeShow:
		if res, ok, err := pickTV(); ok {
			return res, err
		}
		for _, e := range found.TVEpisodeResults {
			if e.ShowID != 0 {
				return c.getOrStored(ctx, core.ShowKey(e.ShowID), allowUnfiltered)
			}
		}
		return nil, core.ErrNotFound
	case core.TypeEpisode:
		if res, ok, err := pickEpisode(); ok {
			return res, err
		}
		return nil, core.ErrNotFound
	}
	if source == "tvdb" || source == "tvdb_id" {
		if res, ok, err := pickTV(); ok {
			return res, err
		}
		if res, ok, err := pickMovie(); ok {
			return res, err
		}
	} else {
		if res, ok, err := pickMovie(); ok {
			return res, err
		}
		if res, ok, err := pickTV(); ok {
			return res, err
		}
	}
	if res, ok, err := pickEpisode(); ok {
		return res, err
	}
	return nil, core.ErrNotFound
}

// Apply the same release rule to remote lists and cached responses as SQL reads.
func (c *Catalog) releasedTitles(ctx context.Context, items []core.Title) []core.Title {
	out := make([]core.Title, 0, len(items))
	for _, t := range items {
		if !t.Adult && t.IsReleased(c.now()) && c.visibleFor(ctx, c.visibilityFor(ctx), &t) {
			out = append(out, t)
		}
	}
	return out
}

// searchListRows reads keys' rows with their list facts (hydrateListSlice).
func (c *Catalog) searchListRows(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	out := make(map[core.RatingKey]core.Title, len(keys))
	for part := range store.Chunks(keys, 200) {
		args := make([]any, len(part))
		for i, k := range part {
			args[i] = int64(k)
		}
		rows, err := c.db.QueryContext(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE key IN (`+placeholders(len(part))+`)`, args...)
		if err != nil {
			return nil, err
		}
		var items []core.Title
		for rows.Next() {
			st, err := scanTitle(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			items = append(items, st.t)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if err := c.hydrateListSlice(ctx, items); err != nil {
			return nil, err
		}
		for _, t := range items {
			out[t.Key] = t
		}
	}
	return out, nil
}

// searchCandidateRows reads the same title rows as searchCandidates without
// their facts. It retains key order and the ordinary release and cache rules;
// partial rows stay rows (a cached title is not swapped in).
func (c *Catalog) searchCandidateRows(ctx context.Context, keys []core.RatingKey, unfiltered, partial bool) ([]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = int64(k)
	}
	columns := titleCols
	memoRatings := !unfiltered && reqmemo.Active(ctx)
	if memoRatings {
		columns += ", " + storedEnforcementSQL("catalog_titles")
	}
	q := `SELECT ` + columns + ` FROM catalog_titles WHERE key IN (` + placeholders(len(keys)) + `)`
	if !unfiltered {
		if gc, ga := c.searchGateConds(ctx, "catalog_titles"); gc != "" {
			q += " AND " + gc
			args = append(args, ga...)
		}
	}
	titles, err := c.querySearchRows(ctx, unfiltered, partial, memoRatings, q, args...)
	if err != nil {
		return nil, err
	}
	byKey := make(map[core.RatingKey]core.Title, len(titles))
	for _, t := range titles {
		byKey[t.Key] = t
	}
	out := make([]core.Title, 0, len(keys))
	for _, key := range keys {
		if t, ok := byKey[key]; ok {
			out = append(out, t)
		}
	}
	return out, nil
}

func (c *Catalog) querySearchRows(ctx context.Context, unfiltered, partial, memoRatings bool, query string, args ...any) ([]core.Title, error) {
	gen, minute := c.writeGen.Load(), c.minuteBucket()
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ratings map[core.RatingKey]storedRatingFacts
	if memoRatings {
		ratings = make(map[core.RatingKey]storedRatingFacts)
	}
	var out []core.Title
	for rows.Next() {
		var source scanner = rows
		var enforcement string
		if memoRatings {
			source = extraScan{rows, []any{&enforcement}}
		}
		st, err := scanTitle(source)
		if err != nil {
			return nil, err
		}
		t := st.t
		if t.Adult || (!unfiltered && !t.IsReleased(c.now()) && !c.upcomingMovie(&t)) {
			continue
		}
		if memoRatings {
			ratings[t.Key] = storedRatingFacts{
				found: true, content: t.ContentRating, enforcement: enforcement, certifications: t.ContentRatings,
			}
		}
		if !unfiltered && !partial {
			if cached, ok := c.snapshotTitle(ctx, t.Key, gen, minute); ok {
				t = cached
			}
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Availability may recheck ranked results against summary policy.
	c.rememberStoredRatings(ctx, gen, ratings)
	return out, nil
}

// searchCandidates reads and hydrates titles in the supplied key order;
// partial leaves movies and shows rows (queryTitlesRows).
func (c *Catalog) searchCandidates(ctx context.Context, keys []core.RatingKey, unfiltered, partial bool) ([]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	args := make([]any, len(keys))
	at := make(map[core.RatingKey]int, len(keys))
	for i, k := range keys {
		args[i] = int64(k)
		at[k] = i
	}
	q := `SELECT ` + titleCols + ` FROM catalog_titles WHERE key IN (` + placeholders(len(keys)) + `)`
	if !unfiltered {
		if gc, ga := c.searchGateConds(ctx, "catalog_titles"); gc != "" {
			q += " AND " + gc
			args = append(args, ga...)
		}
	}
	var titles []core.Title
	var err error
	if unfiltered {
		titles, err = c.queryTitlesUnfiltered(ctx, q, args...)
	} else {
		titles, err = c.queryTitlesRows(ctx, false, partial, q, args...)
	}
	if err != nil {
		return nil, err
	}
	sort.SliceStable(titles, func(i, j int) bool { return at[titles[i].Key] < at[titles[j].Key] })
	return titles, nil
}
