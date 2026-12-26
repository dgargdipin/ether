package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A people search checks, for each person whose name matches, that the
// viewer can see at least one title crediting them. Per person that was a
// credit query, a full title read (every credit of every title) and a
// re-read of the portrait title: a statement set per matching person,
// growing with the library. These read a page of people in one fixed
// statement each, and only the facts a visibility decision needs.

// PersonCreditsMany is PersonCreditKeys for several people at once: each
// person's most popular credited titles of the given types (at most limit
// each), with the person's credit rows on them, most popular first.
func (c *Catalog) PersonCreditsMany(ctx context.Context, persons []int64, types []core.MediaType, limit int) (map[int64][]core.PersonCredit, error) {
	out, _, err := c.personCredits(ctx, persons, types, limit, false)
	return out, err
}

// PersonCreditTitles is PersonCreditsMany with the credited titles'
// visibility rows (CachedVisibilityRows, with facts) read in the same
// statements: a people search's credits and the rows it judges them by.
func (c *Catalog) PersonCreditTitles(ctx context.Context, persons []int64, types []core.MediaType, limit int, facts core.TitleFacts) (map[int64][]core.PersonCredit, map[core.RatingKey]core.Title, error) {
	credits, titles, err := c.personCredits(ctx, persons, types, limit, true)
	if err != nil {
		return nil, nil, err
	}
	items := make([]core.Title, 0, len(titles))
	for _, t := range titles {
		items = append(items, t)
	}
	if err := c.hydrateFacts(ctx, items, facts|c.viewerPolicyFacts(ctx)|c.policyFacts(c.visibilityFor(ctx))); err != nil {
		return nil, nil, err
	}
	visibility, err := c.unscopedListReleaseFacts(ctx, items)
	if err != nil {
		return nil, nil, err
	}
	rows := make(map[core.RatingKey]core.Title, len(items))
	for i := range items {
		if items[i].Type != core.TypeSeason && c.visibleTitleAt(visibility, &items[i]) {
			rows[items[i].Key] = items[i]
		}
	}
	return credits, rows, nil
}

// personCredits reads persons' credits in one statement, a row per credit;
// withTitles also reads each credited title's row. The people are one bound
// list and each person's most popular titles are read for that person
// (correlated), so the statement is the same for any number of people.
func (c *Catalog) personCredits(ctx context.Context, persons []int64, types []core.MediaType, limit int, withTitles bool) (map[int64][]core.PersonCredit, map[core.RatingKey]core.Title, error) {
	out := map[int64][]core.PersonCredit{}
	titles := map[core.RatingKey]core.Title{}
	list := make([]core.RatingKey, 0, len(persons))
	for _, p := range persons {
		if p > 0 {
			list = append(list, core.RatingKey(p))
		}
	}
	if len(list) == 0 || len(types) == 0 || limit <= 0 {
		return out, titles, nil
	}
	cols := ""
	var gateArgs []any
	var showProofs *sync.Map
	if withTitles {
		cols = qualifiedTitleCols("t") + ", "
		if filter, ok := GateFilterFrom(ctx); ok && filter.Type == core.TypeShow {
			if proofs := c.searchShowEvidence(ctx, filter, c.writeGen.Load()); proofs != nil {
				if predicate, values := c.publishedShowCondition(ctx, "t", filter); predicate != "" {
					showProofs, gateArgs = proofs, values
					cols += "CASE WHEN t.type='show' THEN (" + predicate + ") END, "
				}
			}
		}
	}
	// Each person's most popular credited titles, then that person's
	// credit rows on them. SQLite has no LATERAL: a table-valued function's
	// argument may name the tables before it, so the person's keys come as
	// one JSON array, and the rank row gives each key's popularity exactly.
	person := "CAST(pj.value AS BIGINT)"
	postgres := store.DialectOf(c.db) == store.Postgres
	top, topArgs := personTopCreditsSQL(person, nil, types, limit)
	rankJoin := "catalog_person_title_rank k ON k.key=kj.value AND k.person_tmdb=pj.value"
	if !c.personRankComplete(ctx) {
		// Until the rank table is filled after an upgrade, the credits
		// themselves give each person's titles, and the title its
		// popularity (personCreditKeysQuery).
		top, topArgs = personCreditWalkSQL(person, nil, types, limit, postgres)
		rankJoin = "catalog_titles k ON k.key=kj.value"
	}
	from := ` FROM json_each(?) AS pj
		CROSS JOIN json_each((SELECT json_group_array(key) FROM (` + top + `) AS top)) AS kj
		CROSS JOIN ` + rankJoin
	creditJoin := ` CROSS JOIN catalog_credits cr ON cr.person_tmdb=` + person + ` AND cr.key=k.key
		LEFT JOIN catalog_people pp ON pp.person_tmdb=cr.person_tmdb`
	titleJoin := ` CROSS JOIN catalog_titles t ON t.key=k.key`
	if postgres {
		from = ` FROM json_array_elements_text(CAST(? AS JSON)) AS pj
		CROSS JOIN LATERAL (` + top + `) AS k`
		// Keep the top keys as the driver. Pulling these joins up lets
		// PostgreSQL scan the credit, person or title table to match a
		// result that already has both its person ID and its title key.
		creditJoin = ` CROSS JOIN LATERAL (
			SELECT kind,name,role,thumb,provider_id,ord FROM catalog_credits
			WHERE person_tmdb=` + person + ` AND key=k.key OFFSET 0
		) AS cr LEFT JOIN LATERAL (
			SELECT imdb FROM catalog_people WHERE person_tmdb=` + person + ` OFFSET 0
		) AS pp ON TRUE`
		titleJoin = ` CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=k.key OFFSET 0) AS t`
	}
	join := ""
	if withTitles {
		join = titleJoin
	}
	query := `SELECT ` + cols + person + ` AS person, k.key AS credit_key, k.popularity AS credit_popularity, cr.kind AS kind, cr.name AS name, cr.role AS role, cr.thumb AS thumb, cr.provider_id AS provider_id, COALESCE(pp.imdb,'') AS imdb, cr.ord AS ord` +
		from + creditJoin + join
	args := append(append(append([]any{}, gateArgs...), ratingKeyJSON(list)), topArgs...)
	type rankedCredit struct {
		credit     core.PersonCredit
		popularity float64
		order      int64
	}
	ranked := make(map[int64][]rankedCredit)
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var person, key, ord int64
		var pop float64
		var cr core.PersonCredit
		dest := []any{&person, &key, &pop, &cr.Kind, &cr.Person.Name, &cr.Person.Role, &cr.Person.ThumbPath, &cr.Person.ID, &cr.Person.IMDB, &ord}
		if withTitles {
			var admitted sql.NullBool
			if showProofs != nil {
				dest = append([]any{&admitted}, dest...)
			}
			st, err := scanTitle(extraScan{rows, dest})
			if err != nil {
				rows.Close()
				return nil, nil, err
			}
			titles[st.t.Key] = st.t
			if admitted.Valid {
				showProofs.Store(st.t.Key, admitted.Bool)
			}
			cr.Browsable = st.browsable
		} else if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return nil, nil, err
		}
		cr.Key, cr.Person.TMDB = core.RatingKey(key), person
		ranked[person] = append(ranked[person], rankedCredit{cr, pop, ord})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	// Order only the bounded proof rows. A compound SQL ORDER BY can make
	// SQLite budget a temporary sort over the underlying credit index.
	for person, credits := range ranked {
		sort.SliceStable(credits, func(i, j int) bool {
			a, b := credits[i], credits[j]
			switch {
			case a.popularity != b.popularity:
				return a.popularity > b.popularity
			case a.credit.Key != b.credit.Key:
				return a.credit.Key < b.credit.Key
			case a.credit.Kind != b.credit.Kind:
				return a.credit.Kind < b.credit.Kind
			default:
				return a.order < b.order
			}
		})
		ordered := make([]core.PersonCredit, len(credits))
		for i, row := range credits {
			ordered[i] = row.credit
		}
		out[person] = ordered
	}
	return out, titles, nil
}

// qualifiedTitleCols is titleCols read through alias.
func qualifiedTitleCols(alias string) string {
	cols := strings.Split(titleCols, ",")
	for i := range cols {
		cols[i] = alias + "." + strings.TrimSpace(cols[i])
	}
	return strings.Join(cols, ",")
}

type personKey struct {
	person int64
	key    core.RatingKey
}

// CachedVisibleTitles is CachedCreditTitles for a visibility decision only:
// the stored rows, plus the facts visibility rules and the release gate
// read when they read any, without credits or alternative titles.
func (c *Catalog) CachedVisibleTitles(ctx context.Context, keys []core.RatingKey, cfg config.Catalog, now time.Time, facts core.TitleFacts, needsAvailabilityFacts func(core.Title) bool) (map[core.RatingKey]core.Title, error) {
	return c.cachedPeopleVisibility(ctx, keys, cfg, now, facts, needsAvailabilityFacts, false)
}

// CachedPeopleParents reads only the facts used for inherited credit policy.
func (c *Catalog) CachedPeopleParents(ctx context.Context, keys []core.RatingKey, cfg config.Catalog, now time.Time, facts core.TitleFacts, needsAvailabilityFacts func(core.Title) bool) (map[core.RatingKey]core.Title, error) {
	return c.cachedPeopleVisibility(ctx, keys, cfg, now, facts, needsAvailabilityFacts, true)
}

func (c *Catalog) cachedPeopleVisibility(ctx context.Context, keys []core.RatingKey, cfg config.Catalog, now time.Time, facts core.TitleFacts, needsAvailabilityFacts func(core.Title) bool, parentPolicy bool) (map[core.RatingKey]core.Title, error) {
	facts |= c.policyFacts(c.visibilityFilter())
	if parentPolicy || cfg.ReleaseMode == config.ModeDigital {
		facts |= core.FactHomeRelease
	}
	if len(keys) == 0 {
		return map[core.RatingKey]core.Title{}, nil
	}
	args := make([]any, len(keys))
	for i, key := range keys {
		args[i] = int64(key)
	}
	items, err := c.readVisibilityRows(ctx, args, facts)
	if err != nil {
		return nil, err
	}
	return c.peopleVisibilityFromRows(ctx, items, cfg, now, facts, needsAvailabilityFacts, parentPolicy)
}

func (c *Catalog) peopleVisibilityFromRows(ctx context.Context, items []core.Title, cfg config.Catalog, now time.Time, facts core.TitleFacts, needsAvailabilityFacts func(core.Title) bool, parentPolicy bool) (map[core.RatingKey]core.Title, error) {
	filter := c.visibilityFilter()
	digital := cfg.ReleaseMode == config.ModeDigital
	out := make(map[core.RatingKey]core.Title, len(items))
	if err := c.hydratePeopleAvailability(ctx, items, facts, needsAvailabilityFacts); err != nil {
		return nil, err
	}
	var seasons []*core.Title
	var pending []core.RatingKey
	for i := range items {
		t := &items[i]
		if t.Type == core.TypeSeason {
			seasons = append(seasons, t)
		}
		if digital && t.Type == core.TypeMovie && t.IsReleased(now) &&
			!homeReleaseVisible(t, now, cfg.HomeReleaseOffsetDays) {
			pending = append(pending, t.Key)
		}
	}
	if len(seasons) > 0 {
		if err := applyAiredCounts(ctx, c.db, now, seasons, c, c.WriteGeneration()); err != nil {
			return nil, err
		}
	}
	// Parent-proof visibility historically uses the unscoped list gate.
	// Share its release evidence without inheriting collection exceptions.
	releases, err := c.readObservedHomeReleases(ctx, pending)
	if err != nil {
		return nil, err
	}
	parentCtx := context.Background()
	if observed, ok := releases.Value(observedHomeReleaseKey{c}).(map[core.RatingKey]bool); ok {
		parentCtx = context.WithValue(parentCtx, observedHomeReleaseKey{c}, observed)
	}
	for i := range items {
		t := &items[i]
		if parentPolicy && !c.visibleTitleAt(parentCtx, t) {
			continue
		}
		upcoming := cfg.ShowUpcomingMovies && t.Type == core.TypeMovie && !t.Released.IsZero() && t.Released.After(now)
		if t.Adult || (!upcoming && !t.IsReleased(now)) || (!c.isTitleOrShowOwnerIncluded(t) && filter.Hidden(ctx, t)) || (!upcoming && digital && !c.homeVisibleAt(releases, t, now, cfg.HomeReleaseOffsetDays)) || (t.Type == core.TypeSeason && !listableSeason(t, now)) {
			continue
		}
		out[t.Key] = *t
	}
	return out, nil
}

// CachedVisibilityRows is CachedGetMany for a visibility decision: stored
// rows that pass the list gates, with the facts the catalogue's policy for
// ctx's viewer reads (viewerPolicyFacts) and facts, the caller's own, and
// without credits. The partial titles are not cached.
func (c *Catalog) CachedVisibilityRows(ctx context.Context, keys []core.RatingKey, facts core.TitleFacts) (map[core.RatingKey]core.Title, error) {
	return c.cachedVisibilityRows(ctx, keys, facts, false)
}

// CachedPlaylistVisibilityRows projects child episode release and inherited
// policy fields too, for playlists that only render membership counts.
func (c *Catalog) CachedPlaylistVisibilityRows(ctx context.Context, keys []core.RatingKey, facts core.TitleFacts) (map[core.RatingKey]core.Title, error) {
	return c.cachedVisibilityRows(ctx, keys, facts, true)
}

func (c *Catalog) cachedVisibilityRows(ctx context.Context, keys []core.RatingKey, facts core.TitleFacts, children bool) (map[core.RatingKey]core.Title, error) {
	out := make(map[core.RatingKey]core.Title, len(keys))
	// A full snapshot already has every requested fact. Reuse it exactly as
	// CachedGetMany does, so repeated policy/facet checks on a listing do
	// not replace cache hits with fresh SQL reads. Partial rows stay uncached.
	gen, minute := c.writeGen.Load(), c.minuteBucket()
	var missing []core.RatingKey
	for _, key := range keys {
		if title, ok := c.snapshotTitle(ctx, key, gen, minute); ok {
			if children && c.canProjectAlternateOrders() && (title.Type == core.TypeEpisode || title.Type == core.TypeSeason) {
				missing = append(missing, key)
				continue
			}
			if (children || title.Type != core.TypeSeason) && c.cachedListVisible(&title) {
				out[key] = title
			}
			continue
		}
		missing = append(missing, key)
	}
	facts |= c.viewerPolicyFacts(ctx) | c.policyFacts(c.visibilityFor(ctx))
	var items []core.Title
	if len(missing) > 0 {
		// The visibility query binds large key sets as one JSON array.
		args := make([]any, len(missing))
		for i, k := range missing {
			args[i] = int64(k)
		}
		var err error
		items, err = c.readVisibilityRows(ctx, args, facts)
		if err != nil {
			return nil, err
		}
	}
	if children {
		for _, item := range items {
			if item.Type == core.TypeSeason {
				if err := c.airedCounts(ctx, items); err != nil {
					return nil, err
				}
				break
			}
		}
		if err := c.hydrateShowPolicy(ctx, items); err != nil {
			return nil, err
		}
		if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
			return nil, err
		}
	}
	for i := range items {
		if (children || items[i].Type != core.TypeSeason) && c.cachedListVisible(&items[i]) {
			out[items[i].Key] = items[i]
		}
	}
	return out, nil
}

// CachedPolicyRows is a batched, local-only counterpart to CachedGet for policy
// decisions (such as Live TV search). It reuses cached full titles when present
// and batch-hydrates missing rows with only visibility facts and parent-show
// policy inheritance—never trailers, credits, or alternative titles—and never
// populates the full-title cache with partial rows.
func (c *Catalog) CachedPolicyRows(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	out := make(map[core.RatingKey]core.Title, len(keys))
	gen, minute := c.writeGen.Load(), c.minuteBucket()
	seen := make(map[core.RatingKey]bool, len(keys))
	var missing []core.RatingKey
	for _, key := range keys {
		if key == 0 || seen[key] {
			continue
		}
		seen[key] = true
		if title, ok := c.snapshotTitle(ctx, key, gen, minute); ok {
			if c.visibleTitle(&title) {
				out[key] = title
			}
			continue
		}
		missing = append(missing, key)
	}
	if len(missing) > 0 {
		part := missing
		args := make([]any, len(part))
		for i, k := range part {
			args[i] = int64(k)
		}
		ph, bound := c.hydrationKeys(args)
		rows, err := c.db.QueryContext(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE key IN (`+ph+`)`, bound...)
		if err != nil {
			return nil, err
		}
		var items []core.Title
		hasSeasons := false
		for rows.Next() {
			st, err := scanTitle(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			if st.t.Type == core.TypeSeason {
				hasSeasons = true
			}
			items = append(items, st.t)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return out, nil
		}
		if hasSeasons {
			if err := c.airedCounts(ctx, items); err != nil {
				return nil, err
			}
		}
		if err := c.hydrateFacts(ctx, items, core.VisibilityFacts); err != nil {
			return nil, err
		}
		if err := c.hydrateShowPolicy(ctx, items); err != nil {
			return nil, err
		}
		for i := range items {
			if c.visibleTitle(&items[i]) {
				out[items[i].Key] = items[i]
			}
		}
	}
	return out, nil
}

// hydrateShowPolicy applies only the parent-show fields read by visibility and
// content-rating policy checks (title, ratings, certifications, keywords) for
// seasons and episodes, without reading alternative titles or sibling seasons.
func (c *Catalog) hydrateShowPolicy(ctx context.Context, items []core.Title) error {
	shows := map[core.RatingKey]*showPolicy{}
	var showArgs []any
	for i := range items {
		if items[i].Type != core.TypeSeason && items[i].Type != core.TypeEpisode {
			continue
		}
		if k := items[i].ShowKey; k != 0 && shows[k] == nil {
			shows[k] = &showPolicy{}
			showArgs = append(showArgs, int64(k))
		}
	}
	if len(shows) == 0 {
		return nil
	}
	{
		ph, bound := c.hydrationKeys(showArgs)
		query := `SELECT t.key,t.title,t.content_rating,t.enforcement_rating,t.certifications,` +
			textFactList(c.db, "catalog_keywords", "keyword", "t.key") +
			` FROM catalog_titles t WHERE t.key IN (` + ph + `)`
		rows, err := c.db.QueryContext(ctx, query, bound...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var key core.RatingKey
			var show showPolicy
			var certificates, keywords string
			if err := rows.Scan(&key, &show.title, &show.contentRating, &show.enforcementRating, &certificates, &keywords); err != nil {
				rows.Close()
				return err
			}
			show.certifications = decodeCertifications(certificates)
			if keywords != "[]" {
				if err := json.Unmarshal([]byte(keywords), &show.keywords); err != nil {
					rows.Close()
					return err
				}
				sort.Strings(show.keywords)
			}
			shows[key] = &show
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	for i := range items {
		if items[i].Type != core.TypeSeason && items[i].Type != core.TypeEpisode {
			continue
		}
		show := shows[items[i].ShowKey]
		if show == nil {
			continue
		}
		show.apply(&items[i])
	}
	return nil
}

type showPolicy struct {
	title, contentRating, enforcementRating string
	certifications                          map[string]string
	keywords                                []string
}

func (show *showPolicy) apply(item *core.Title) {
	if len(item.Keywords) == 0 && len(show.keywords) > 0 {
		item.Keywords = uniqueStrings(append([]string(nil), show.keywords...))
	}
	if item.ShowTitle == "" && show.title != "" {
		item.ShowTitle = show.title
	}
	if item.ContentRating == "" && show.contentRating != "" {
		item.ContentRating = show.contentRating
	}
	if len(item.ContentRatings) == 0 && len(show.certifications) > 0 {
		item.ContentRatings = maps.Clone(show.certifications)
	}
	if item.EnforcementRating == "" {
		if enf := contentrating.EffectiveEnforcement(show.enforcementRating, item.ContentRating, item.Adult, show.keywords); enf != "" {
			item.EnforcementRating = enf
		}
	}
}
