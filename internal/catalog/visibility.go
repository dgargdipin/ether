package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// VisibilityFilter returns the compiled canonical library visibility filter.
func (c *Catalog) VisibilityFilter() *libraryfilter.Filter {
	return c.visibilityFilter()
}

// visibilityFilter is the discovery filter: every rule applies.
func (c *Catalog) visibilityFilter() *libraryfilter.Filter {
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()
	return c.visibility
}

// visibleFor is visibleWith for ctx's viewer, failing closed for a strict one.
func (c *Catalog) visibleFor(ctx context.Context, f *libraryfilter.Filter, t *core.Title) bool {
	id := core.CatalogViewerID(ctx)
	if t != nil && !c.hasCustomViewerRules(id) && c.isTitleOrShowOwnerIncluded(t) {
		return c.visibleWith(nil, t)
	}
	return c.strictVisible(f, c.strictViewer(id, core.CatalogViewerRestricted(ctx)), t)
}

// visibilityFor picks the precompiled filter for ctx. An explicit search
// skips rules the owner limited to browsing; everything else browses.
func (c *Catalog) visibilityFor(ctx context.Context) *libraryfilter.Filter {
	if core.CatalogCandidates(ctx) {
		return nil
	}
	if f, ok := core.LibraryVisibilityScope(ctx); ok {
		return c.libraryViewerPolicy(f, core.CatalogViewerID(ctx), core.DiscoveryRulesWaived(ctx))
	}
	return c.viewerFilter(core.CatalogViewerID(ctx), core.DiscoveryRulesWaived(ctx))
}

func (c *Catalog) searchFilter() *libraryfilter.Filter {
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()
	return c.searchVis
}

// Visible applies every visibility rule, as browsing and recommendations do.
func (c *Catalog) Visible(t *core.Title) bool {
	if c.isTitleOrShowOwnerIncluded(t) {
		return c.visibleWith(nil, t)
	}
	return c.visibleWith(c.visibilityFilter(), t)
}

// SearchVisible skips rules limited to browsing, for explicit search results.
func (c *Catalog) SearchVisible(t *core.Title) bool {
	return c.SearchVisibleInScope(context.Background(), t)
}

// SearchVisibleInScope checks credited titles for ranked section search.
func (c *Catalog) SearchVisibleInScope(ctx context.Context, t *core.Title) bool {
	if c.isTitleOrShowOwnerIncluded(t) {
		return c.visibleWith(nil, t)
	}
	policy := c.searchFilter()
	if f, ok := core.LibraryVisibilityScope(ctx); ok {
		policy = libraryBrowsePolicy(f, policy)
	}
	return c.visibleWith(policy, t)
}

func (c *Catalog) visibleWith(f *libraryfilter.Filter, t *core.Title) bool {
	return !f.Hidden(t) && (c.upcomingMovie(t) || !(c.config().ReleaseMode == config.ModeDigital) || c.homeVisible(t))
}

type storedRatingFacts struct {
	found                bool
	content, enforcement string
	certifications       map[string]string
}

type requestStoredRatingFacts struct {
	mu    sync.Mutex
	byKey map[core.RatingKey]storedRatingFacts
}

func (c *Catalog) storedRatingMemo(ctx context.Context, generation uint64) *requestStoredRatingFacts {
	if snapshot := c.searchSnapshots(ctx); snapshot != nil {
		generation = snapshot.generation
	}
	facts, _ := reqmemo.Do(ctx, fmt.Sprintf("catalog:stored-ratings:%p:%d", c, generation), func() (*requestStoredRatingFacts, error) {
		return &requestStoredRatingFacts{byKey: make(map[core.RatingKey]storedRatingFacts)}, nil
	})
	return facts
}

func storedEnforcementSQL(table string) string {
	return `CASE WHEN enforcement_rating<>'' THEN enforcement_rating WHEN content_rating='' AND (` + adultKeywordsExistsSQL(table+".key") + `) THEN '` + contentrating.UncertifiedAdult + `' ELSE '' END`
}

func (c *Catalog) rememberStoredRatings(ctx context.Context, generation uint64, ratings map[core.RatingKey]storedRatingFacts) {
	if len(ratings) == 0 {
		return
	}
	memo := c.storedRatingMemo(ctx, generation)
	memo.mu.Lock()
	maps.Copy(memo.byKey, ratings)
	memo.mu.Unlock()
}

// loadStoredRatings copies known local certifications onto remote summaries.
// Repeated ranking passes often share titles but carry different summaries.
// Share the stored facts, then apply them to each summary independently.
func (c *Catalog) loadStoredRatings(ctx context.Context, out []core.Title, idx map[core.RatingKey][]int) error {
	if c == nil || c.db == nil || len(out) == 0 {
		return nil
	}
	facts := c.storedRatingMemo(ctx, c.writeGen.Load())
	facts.mu.Lock()
	defer facts.mu.Unlock()
	var missing []core.RatingKey
	for key := range idx {
		if _, ok := facts.byKey[key]; !ok {
			missing = append(missing, key)
		}
	}
	enfCol := storedEnforcementSQL("catalog_titles")
	if len(missing) > 1 && store.DialectOf(c.db) != store.Postgres {
		rows, err := c.db.QueryContext(ctx, `SELECT key, content_rating, `+enfCol+`, certifications FROM catalog_titles WHERE key IN (SELECT value FROM json_each(?))`, ratingKeyJSON(missing))
		if err != nil {
			return err
		}
		loaded := make(map[core.RatingKey]storedRatingFacts, len(missing))
		for rows.Next() {
			var key core.RatingKey
			var fact storedRatingFacts
			var raw string
			if err := rows.Scan(&key, &fact.content, &fact.enforcement, &raw); err != nil {
				rows.Close()
				return err
			}
			fact.found = true
			fact.certifications = decodeCertifications(raw)
			loaded[key] = fact
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, key := range missing {
			facts.byKey[key] = loaded[key]
		}
	} else {
		for part := range store.Chunks(missing, 200) {
			args := make([]any, len(part))
			for i, key := range part {
				args[i] = key
			}
			rows, err := c.db.QueryContext(ctx, `SELECT key, content_rating, `+enfCol+`, certifications FROM catalog_titles WHERE key IN (`+placeholders(len(args))+`)`, args...)
			if err != nil {
				return err
			}
			loaded := make(map[core.RatingKey]storedRatingFacts, len(part))
			for rows.Next() {
				var key core.RatingKey
				var fact storedRatingFacts
				var raw string
				if err := rows.Scan(&key, &fact.content, &fact.enforcement, &raw); err != nil {
					rows.Close()
					return err
				}
				fact.found = true
				fact.certifications = decodeCertifications(raw)
				loaded[key] = fact
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			for _, key := range part {
				facts.byKey[key] = loaded[key]
			}
		}
	}
	for key, indexes := range idx {
		fact := facts.byKey[key]
		if !fact.found {
			continue
		}
		for _, i := range indexes {
			if fact.content != "" {
				out[i].ContentRating = fact.content
			}
			if len(out[i].ContentRatings) == 0 && len(fact.certifications) > 0 {
				out[i].ContentRatings = maps.Clone(fact.certifications)
			}
			if enf := contentrating.EffectiveEnforcement(fact.enforcement, out[i].ContentRating, out[i].Adult, out[i].Keywords); enf != "" {
				out[i].EnforcementRating = enf
			}
		}
	}
	return nil
}

// FilterVisibility enriches remote summaries with already-known local facets;
// there are no detail fetches or indexer calls. Unknown metadata stays unknown,
// and for a restricted viewer an undetailed summary their rules cannot judge
// is dropped (fail closed).
// An explicit search context (core.WithExplicitSearch) skips rules the owner
// limited to browsing.
func (c *Catalog) FilterVisibility(ctx context.Context, ts []core.Title) []core.Title {
	if len(ts) == 0 {
		return ts
	}
	f := c.visibilityFor(ctx)
	if f.Passive() && !(c.config().ReleaseMode == config.ModeDigital) {
		out := make([]core.Title, len(ts))
		copy(out, ts)
		idx := make(map[core.RatingKey][]int, len(out))
		for i, t := range out {
			idx[t.Key] = append(idx[t.Key], i)
		}
		if err := c.loadStoredRatings(ctx, out, idx); err != nil {
			return nil
		}
		return out
	}
	out := make([]core.Title, 0, len(ts))
	idx := map[core.RatingKey][]int{}
	for _, t := range ts {
		if _, ok := idx[t.Key]; !ok {
			idx[t.Key] = []int{len(out)}
			out = append(out, t)
		}
	}
	ts = out
	// Remote search summaries omit countries, and may omit genres. They also
	// omit certification (movieToTitle / tvToTitle). ts is deduplicated above,
	// so chunking bounds the IN parameters without querying a key twice.
	// A stored content rating replaces a summary value so library SQL and this
	// pass agree: a known allowed rating is not treated as missing, and a
	// known blocked rating is not revealed by a summary that says otherwise.
	// An empty local rating leaves the summary rating, if it has one.
	const batch = 200
	facts := core.VisibilityFacts
	if candidate := core.SearchCandidatesFrom(ctx); candidate != nil {
		facts = f.Facts() | candidate.Facts
	}
	fields := [...]struct {
		fact          core.TitleFacts
		table, column string
	}{
		{core.FactCountries, "catalog_countries", "country"},
		{core.FactGenres, "catalog_genres", "genre"},
		{core.FactStudios, "catalog_studios", "studio"},
		{core.FactKeywords, "catalog_keywords", "keyword"},
	}
	columns := make([]string, len(fields))
	for i, field := range fields {
		columns[i] = "'[]'"
		if facts&field.fact != 0 {
			columns[i] = textFactList(c.db, field.table, field.column, "t.key")
		}
	}
	for chunk := range store.Chunks(ts, batch) {
		values := strings.TrimSuffix(strings.Repeat("(CAST(? AS BIGINT)),", len(chunk)), ",")
		rows, err := c.db.QueryContext(ctx, "WITH wanted(key) AS (VALUES "+values+") SELECT t.key,"+strings.Join(columns, ",")+
			" FROM wanted t", keyArgs(chunk)...)
		if err != nil {
			return nil
		}
		for rows.Next() {
			var key core.RatingKey
			var raw [4]string
			if err := rows.Scan(&key, &raw[0], &raw[1], &raw[2], &raw[3]); err != nil {
				rows.Close()
				return nil
			}
			for _, i := range idx[key] {
				for n, dest := range []*[]string{&out[i].Countries, &out[i].Genres, &out[i].Studios, &out[i].Keywords} {
					if raw[n] == "[]" {
						continue
					}
					var values []string
					if err := json.Unmarshal([]byte(raw[n]), &values); err != nil {
						rows.Close()
						return nil
					}
					for _, value := range values {
						*dest = appendUnique(*dest, value)
					}
				}
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil
		}
	}
	for i := range out {
		out[i].Genres = uniqueStrings(out[i].Genres)
		out[i].Keywords = uniqueStrings(out[i].Keywords)
		out[i].Studios = uniqueStrings(out[i].Studios)
		out[i].Countries = uniqueStrings(out[i].Countries)
	}
	if err := c.loadStoredRatings(ctx, out, idx); err != nil {
		return nil
	}
	// A restricted viewer's rules must not wave through a summary they
	// cannot judge: a condition on an unknown field answers "no match", so
	// "hide rated R and above" would show an uncertified search hit. Titles
	// the catalogue holds details for are judged on those details, as
	// browsing judges them; anything else that is undecidable is dropped.
	viewerID := core.CatalogViewerID(ctx)
	allowIncluded := !c.hasCustomViewerRules(viewerID)
	strict := !f.Passive() && c.strictViewer(viewerID, core.CatalogViewerRestricted(ctx))
	detailed := map[int]bool{}
	if strict {
		for chunk := range store.Chunks(ts, batch) {
			part := chunk
			if err := c.scanPairs(ctx, "SELECT key, '1' FROM catalog_titles WHERE key IN ("+placeholders(len(part))+") AND detail<>0", keyArgs(part), func(i int, _ string) {
				detailed[i] = true
			}, idx); err != nil {
				return nil
			}
		}
	}
	if c.config().ReleaseMode == config.ModeDigital {
		if err := c.hydrateHomeRelease(ctx, out); err != nil {
			return nil
		}
	}
	keep := out[:0]
	for i := range out {
		included := allowIncluded && c.isTitleOrShowOwnerIncluded(&out[i])
		if !included && strict && !detailed[i] && !f.Decidable(&out[i]) {
			continue
		}
		if (included || !f.Hidden(&out[i])) && (c.upcomingMovie(&out[i]) || !(c.config().ReleaseMode == config.ModeDigital) || c.homeVisible(&out[i])) {
			keep = append(keep, out[i])
		}
	}
	return keep
}

type VisibilityRulePreview struct {
	Movies int `json:"movies"`
	Shows  int `json:"shows"`
}

type VisibilityPreview struct {
	Total          int                     `json:"total"`
	Hidden         int                     `json:"hidden"`
	Visible        int                     `json:"visible"`
	Movies         int                     `json:"movies"`
	Shows          int                     `json:"shows"`
	UnknownCountry int                     `json:"unknownCountry"`
	Items          []core.Title            `json:"items"`
	Shown          []core.Title            `json:"shown"`
	Rules          []VisibilityRulePreview `json:"rules"`
}

func (c *Catalog) PreviewVisibility(ctx context.Context, specs []core.LibraryExclusion) (any, error) {
	return c.PreviewVisibilityPolicy(ctx, specs, "")
}

func (c *Catalog) PreviewVisibilityPolicy(ctx context.Context, specs []core.LibraryExclusion, fallback string) (any, error) {
	return c.PreviewVisibilityScoped(ctx, specs, fallback, nil)
}

func libraryBrowsePolicy(f core.Filter, policy *libraryfilter.Filter) *libraryfilter.Filter {
	if ownedLibrarySource(f) {
		policy, _ = policy.ForArrLibrary()
	}
	return policy
}

func (c *Catalog) PreviewVisibilityScoped(ctx context.Context, specs []core.LibraryExclusion, fallback string, scopeFilter *core.Filter) (any, error) {
	if scopeFilter != nil {
		if err := c.ensureCatalogueSources(ctx, *scopeFilter); err != nil {
			return nil, err
		}
	}
	keptSpecs, keptIndices := libraryfilter.PreviewableRules(specs)
	f, err := c.compileLibraryRules(keptSpecs, fallback)
	if err != nil {
		return nil, err
	}
	if scopeFilter != nil && ownedLibrarySource(*scopeFilter) {
		var indices []int
		f, indices = f.ForArrLibrary()
		if indices != nil {
			for i, index := range indices {
				keptIndices[i] = keptIndices[index]
			}
			keptIndices = keptIndices[:len(indices)]
		}
	}
	f = f.ForDialect(store.DialectOf(c.db))
	where, args := f.SQLHidden()
	p := VisibilityPreview{Items: []core.Title{}, Shown: []core.Title{}, Rules: []VisibilityRulePreview{}}
	scope, scopeArgs := mirrorBrowsableWhere, []any(nil)
	if scopeFilter != nil {
		sf := *scopeFilter
		sf.RuleVisibility = "all"
		scope, scopeArgs, err = c.browseWhere(sf)
		if err != nil {
			return nil, err
		}
	} else if cfg := c.config(); cfg.ReleaseMode == config.ModeDigital {
		scope += " AND " + homeReleaseSQL("t")
		scopeArgs = []any{homeReleaseCutoff(c.now()), homeReleaseDeadline(c.now(), cfg.HomeReleaseOffsetDays)}
	}
	err = c.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN NOT EXISTS(SELECT 1 FROM catalog_countries co WHERE co.key=t.key) THEN 1 ELSE 0 END),0) FROM catalog_titles t WHERE `+scope, scopeArgs...).Scan(&p.Total, &p.UnknownCountry)
	if err != nil {
		return nil, err
	}
	base := scope + " AND (" + where + ")"
	args = append(append([]any(nil), scopeArgs...), args...)
	err = c.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN t.type='movie' THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN t.type='show' THEN 1 ELSE 0 END),0) FROM catalog_titles t WHERE `+base, args...).Scan(&p.Hidden, &p.Movies, &p.Shows)
	if err != nil {
		return nil, err
	}
	p.Visible = p.Total - p.Hidden
	if p.Visible < 0 {
		p.Visible = 0
	}
	read := c.queryTitles
	if scopeFilter != nil && ownedLibrarySource(*scopeFilter) {
		read = c.queryPagedTitles
	}
	p.Items, err = read(ctx, `SELECT `+prefixedCols("t")+` FROM catalog_titles t WHERE `+base+` ORDER BY t.popularity DESC,t.key LIMIT 24`, args...)
	if err != nil {
		return nil, err
	}
	if p.Items == nil {
		p.Items = []core.Title{}
	}
	shownWhere, shownArgs := f.SQLHidden()
	shownArgs = append(append([]any(nil), scopeArgs...), shownArgs...)
	p.Shown, err = read(ctx, `SELECT `+prefixedCols("t")+` FROM catalog_titles t WHERE `+scope+` AND NOT (`+shownWhere+`) ORDER BY t.popularity DESC,t.key LIMIT 24`, shownArgs...)
	if err != nil {
		return nil, err
	}
	if p.Shown == nil {
		p.Shown = []core.Title{}
	}
	if len(specs) > 0 {
		p.Rules = make([]VisibilityRulePreview, len(specs))
	}
	sel, catchArgs := f.CatchCountsSQL()
	if sel != "" {
		row := c.db.QueryRowContext(ctx, `SELECT `+sel+` FROM catalog_titles t WHERE `+scope, append(append([]any(nil), catchArgs...), scopeArgs...)...)
		nums := make([]int, len(keptIndices)*2)
		dest := make([]any, len(nums))
		for i := range nums {
			dest[i] = &nums[i]
		}
		if err = row.Scan(dest...); err != nil {
			return nil, err
		}
		for i, orig := range keptIndices {
			p.Rules[orig] = VisibilityRulePreview{Movies: nums[i*2], Shows: nums[i*2+1]}
		}
	}
	return p, nil
}

func (c *Catalog) compileLibraryRules(rules []core.LibraryExclusion, fallback string) (*libraryfilter.Filter, error) {
	return c.compileLibraryRulesModeForViewer(rules, fallback, false, 0)
}

func (c *Catalog) compileLibraryRulesModeForViewer(rules []core.LibraryExclusion, fallback string, membershipOnly bool, viewerID int64) (*libraryfilter.Filter, error) {
	f, err := libraryfilter.CompilePolicy(rules, fallback)
	if err != nil {
		return nil, libraryfilter.MarkInvalidFilter(err)
	}
	bound, err := c.bindLibraryRulesModeForViewer(f, membershipOnly, viewerID)
	if err != nil {
		return nil, libraryfilter.MarkInvalidFilter(err)
	}
	return bound, nil
}

func (c *Catalog) bindLibraryRules(f *libraryfilter.Filter) (*libraryfilter.Filter, error) {
	return c.bindLibraryRulesModeForViewer(f, false, 0)
}

func (c *Catalog) bindLibraryRulesModeForViewer(f *libraryfilter.Filter, membershipOnly bool, viewerID int64) (*libraryfilter.Filter, error) {
	return f.BindCatalogue(func(p core.Filter) (string, []any, error) {
		if p.AnyOwnerTag || len(p.RequireAnyTags) > 0 {
			predicate, args := ownerTagPredicate(p.RequireAnyTags)
			return predicate, args, nil
		}
		p.LocalOnly = true
		p.CatalogCandidates = true
		if p.Group != nil && p.Group.UserID == 0 && viewerID > 0 {
			g := *p.Group
			g.UserID = viewerID
			p.Group = &g
		}
		where, args, err := c.browseWhereMode(p, membershipOnly)
		if err == nil && where == "" {
			where = "1=1"
		}
		return where, args, err
	}, func(q string, args []any, t *core.Title) bool {
		if t == nil || t.Key == 0 {
			return false
		}
		// Direct lookup decisions use one indexed point read. Browse, counts and
		// facets evaluate the complete policy in their existing SQL statement.
		var count int
		err := c.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM catalog_titles t WHERE t.key=? AND (`+q+`)`, append([]any{int64(t.Key)}, args...)...).Scan(&count)
		return err == nil && count > 0
	}, c.bindLibraryMembership)
}

// CompileLibraryRules validates library writes using the same bound predicates
// as startup and serving, without evaluating or fetching any title.
func (c *Catalog) CompileLibraryRules(rules []core.LibraryExclusion, fallback string) (*libraryfilter.Filter, error) {
	return c.compileLibraryRules(rules, fallback)
}

// searchVisibilityMask evaluates the current viewer over a bounded local
// candidate window. Strict rules with incomplete metadata share one
// indexed detail check per batch instead of probing each title.
func (c *Catalog) searchVisibilityMask(ctx context.Context, f *libraryfilter.Filter, items []core.Title, local map[core.RatingKey]bool) []uint64 {
	mask := make([]uint64, (len(items)+63)/64)
	mark := func(i int) { mask[i/64] |= 1 << (i % 64) }
	viewer := core.CatalogViewerID(ctx)
	custom := c.hasCustomViewerRules(viewer)
	strict := !f.Passive() && (custom || core.CatalogViewerRestricted(ctx))
	var keys []core.RatingKey
	var at map[core.RatingKey][]int
	for i := range items {
		title := &items[i]
		if !local[title.Key] {
			continue
		}
		if !custom && c.isTitleOrShowOwnerIncluded(title) {
			if c.visibleWith(nil, title) {
				mark(i)
			}
			continue
		}
		if !c.visibleWith(f, title) {
			continue
		}
		if !strict || f.Decidable(title) {
			mark(i)
			continue
		}
		if at == nil {
			at = make(map[core.RatingKey][]int)
		}
		if len(at[title.Key]) == 0 {
			keys = append(keys, title.Key)
		}
		at[title.Key] = append(at[title.Key], i)
	}
	for batch := range store.Chunks(keys, 200) {
		args := make([]any, len(batch))
		for i, key := range batch {
			args[i] = key
		}
		err := c.scanPairs(ctx, "SELECT key, '1' FROM catalog_titles WHERE detail<>0 AND key IN ("+placeholders(len(args))+")", args, func(i int, _ string) {
			mark(i)
		}, at)
		if err != nil {
			// An unreadable decision remains denied for this request.
			return mask
		}
	}
	return mask
}
