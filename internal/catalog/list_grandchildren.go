package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// StoredGrandchildren returns, for each of shows it can answer from the
// mirror, exactly what Grandchildren would: the episodes of the show's
// listable seasons, in season and episode order. It answers a show only when
// Grandchildren would not wait on TMDB: the show has its details and every
// listable season is detailed with episodes stored. A stale season that
// Grandchildren would refresh behind the read is refreshed behind this read
// too. Shows it omits must go through Grandchildren. A list page counting
// many shows' episodes reads them in a few batched statements instead of a
// dozen per show.
func (c *Catalog) StoredGrandchildren(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]core.Title, error) {
	return c.storedGrandchildrenBatch(ctx, shows, true)
}

// StoredEpisodeCandidates has the same episode membership and order as
// StoredGrandchildren, but reads only keys, season names, numbering, release dates and adult flags.
// It supports next-episode selection and counts for viewers with no title
// restrictions. Callers must load a chosen title fully before availability
// filters, restricted-viewer policies or rendering it.
func (c *Catalog) StoredEpisodeCandidates(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]core.Title, error) {
	return c.storedGrandchildrenBatch(ctx, shows, false)
}

func (c *Catalog) storedGrandchildrenBatch(ctx context.Context, shows []core.RatingKey, full bool) (map[core.RatingKey][]core.Title, error) {
	out := map[core.RatingKey][]core.Title{}
	if c.canProjectAlternateOrders() {
		canonical, err := c.storedProviderGrandchildren(ctx, shows, out, full)
		if err != nil {
			return nil, err
		}
		shows = canonical
	}
	var need []core.RatingKey
	gen, minute := c.writeGen.Load(), c.minuteBucket()
	c.cacheMu.RLock()
	for _, k := range shows {
		if k.Kind() != core.KindShow {
			continue
		}
		if ent, ok := c.grandCache[k]; ok && ent.gen == gen && ent.minute == minute {
			items := make([]core.Title, len(ent.page.Items))
			for i := range ent.page.Items {
				items[i] = cloneTitle(ent.page.Items[i])
			}
			out[k] = items
			continue
		}
		need = append(need, k)
	}
	c.cacheMu.RUnlock()
	if len(need) > 0 {
		if err := c.storedGrandchildren(ctx, need, gen, minute, out, full); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *Catalog) storedProviderGrandchildren(ctx context.Context, shows []core.RatingKey, out map[core.RatingKey][]core.Title, full bool) ([]core.RatingKey, error) {
	var canonical []core.RatingKey
	shows = uniqueRatingKeys(shows)
	if len(shows) == 0 {
		return nil, nil
	}
	chosen, err := c.readShowOrders(ctx, shows)
	if err != nil {
		return nil, err
	}
	var alternate []core.RatingKey
	for _, id := range shows {
		choice, known := chosen[id]
		if known && providerLayout(&choice.title, choice.order) {
			alternate = append(alternate, id)
			if !full {
				out[id] = []core.Title{}
			}
		} else {
			canonical = append(canonical, id)
		}
	}
	if len(alternate) == 0 {
		return canonical, nil
	}
	scope, args, err := selectedEpisodeScope(store.DialectOf(c.db), alternate, chosen)
	if err != nil {
		return nil, err
	}
	now := c.now()
	args = append(args, now.Unix(), now.UTC().Format(time.DateOnly))
	q := scope + `SELECT ` + prefixedCols("t") + scopedEpisodeTitles + `
 WHERE t.key=e.key AND t.adult=0 AND ` + scopedAired
	if full {
		q += ` AND NOT EXISTS (SELECT 1 FROM chosen_orders o JOIN catalog_order_seasons s
 ON s.show_key=o.show_key AND s.provider=o.provider AND s.order_kind=o.order_kind
 WHERE o.show_key=e.show_key AND s.fetched_at=0 AND (s.air_date='' OR s.air_date<=?))`
		args = append(args, now.UTC().Format(time.DateOnly))
	}
	items, err := c.queryPagedTitles(ctx, q+` ORDER BY e.show_key,e.season,e.episode,e.key`, args...)
	if err != nil {
		return nil, err
	}
	for _, title := range items {
		out[title.ShowKey] = append(out[title.ShowKey], title)
	}
	return canonical, nil
}

func (c *Catalog) storedGrandchildren(ctx context.Context, shows []core.RatingKey, gen uint64, minute int64, out map[core.RatingKey][]core.Title, full bool) error {
	member, keys := c.keyMembership("show_key", false, shows)
	showMember, showKeys := c.keyMembership("key", false, shows)
	// seasonsOfShow: hydrated season rows, then listableSeason.
	all, err := c.queryTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='season' AND key<3900000000000000 AND `+member+` ORDER BY show_key ASC, season ASC`, keys...)
	if err != nil {
		return err
	}
	now := c.now()
	listed := map[core.RatingKey][]core.Title{}
	for i := range all {
		if listableSeason(&all[i], now) {
			listed[all[i].ShowKey] = append(listed[all[i].ShowKey], all[i])
		}
	}
	// Detail readiness, stored season metadata and episode coverage share
	// one read across the page. The following episode read uses only shows
	// that can be answered from their stored layout.
	type mirrored struct{ episodes, pending int }
	type record struct {
		detailed, fresh bool
		episodes        int
	}
	detailed := map[core.RatingKey]bool{}
	have := map[core.RatingKey]map[int]mirrored{}
	records := map[core.RatingKey]map[int]record{}
	from := " FROM catalog_titles" + c.indexedBy("catalog_titles_show")
	readargs := append(append(append(append([]any{}, showKeys...), now.Unix()), keys...), keys...)
	rows, err := c.db.QueryContext(ctx, `
		SELECT 0,key,0,detail,0,0 FROM catalog_titles WHERE type='show' AND `+showMember+`
		UNION ALL
		SELECT 1,show_key,season,COUNT(*),COUNT(CASE WHEN release_known=0 OR released_ts>? THEN 1 END),0`+from+`
		    WHERE type='episode' AND key<5000000000000000 AND `+member+` GROUP BY show_key,season
		UNION ALL
		SELECT 2,show_key,season,detail,detail_at,child_count`+from+`
		    WHERE type='season' AND key<3900000000000000 AND `+member, readargs...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var show core.RatingKey
		var tag, season, n, child int
		var stamp int64
		if err := rows.Scan(&tag, &show, &season, &n, &stamp, &child); err != nil {
			rows.Close()
			return err
		}
		switch tag {
		case 0:
			detailed[show] = n != 0
		case 1:
			if have[show] == nil {
				have[show] = map[int]mirrored{}
			}
			have[show][season] = mirrored{episodes: n, pending: int(stamp)}
		case 2:
			st := storedTitle{detail: n != 0}
			if stamp != 0 {
				st.detailAt = time.Unix(stamp, 0).UTC()
			}
			if records[show] == nil {
				records[show] = map[int]record{}
			}
			records[show][season] = record{detailed: st.detail && stamp != 0, fresh: c.fresh(&st), episodes: child}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	answer := map[core.RatingKey]bool{}
	for _, show := range shows {
		if !detailed[show] {
			continue
		}
		seasons := listed[show]
		latest := 0
		for _, s := range seasons {
			latest = max(latest, s.Season)
		}
		blocking, stale := false, false
		for _, s := range seasons {
			m, ok := have[show][s.Season]
			r := records[show][s.Season]
			switch {
			case !ok || !r.detailed:
				// fetchSeason waits for a season with nothing mirrored.
				blocking = true
			case r.fresh:
			case s.Season != latest && m.pending == 0 && r.episodes <= m.episodes:
			default:
				stale = true
			}
		}
		if blocking {
			continue
		}
		answer[show] = true
		if stale {
			// Grandchildren would refresh it behind the read; so does this.
			_ = c.hydrate(ctx, "grandchildren:"+show.String(), 0, func(ctx context.Context) error {
				_, err := c.Grandchildren(ctx, show)
				return err
			})
		}
	}
	if len(answer) == 0 {
		return nil
	}
	ask := make([]core.RatingKey, 0, len(answer))
	for _, show := range shows {
		if answer[show] {
			ask = append(ask, show)
		}
	}
	query, columns := c.queryTitles, titleCols
	if !full {
		query = c.queryEpisodeCandidates
		columns = "key,show_key,season,episode,released_ts,adult,season_title"
	}
	episodeMember, episodeArgs := c.keyMembership("show_key", false, ask)
	eps, err := query(ctx, `SELECT `+columns+` FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='episode' AND key<5000000000000000 AND `+episodeMember+` ORDER BY show_key ASC, season ASC, episode ASC`, episodeArgs...)
	if err != nil {
		return err
	}
	inSeason := map[core.RatingKey]map[int]bool{}
	for show := range answer {
		inSeason[show] = map[int]bool{}
		for _, s := range listed[show] {
			inSeason[show][s.Season] = true
		}
		out[show] = []core.Title{}
	}
	for _, e := range eps {
		if inSeason[e.ShowKey][e.Season] {
			out[e.ShowKey] = append(out[e.ShowKey], e)
		}
	}
	if full && c.writeGen.Load() == gen {
		c.cacheMu.Lock()
		for show := range answer {
			stored := make([]core.Title, len(out[show]))
			for i := range out[show] {
				stored[i] = cloneTitle(out[show][i])
			}
			if len(c.grandCache) >= 256 {
				c.grandCache = map[core.RatingKey]cachedBrowse{}
			}
			c.grandCache[show] = cachedBrowse{page: core.Page{Items: stored, Total: len(stored)}, gen: gen, minute: minute}
		}
		c.cacheMu.Unlock()
	}
	return nil
}

// queryEpisodeCandidates deliberately does not populate the full-title cache.
// Episode release/adult guards match queryTitles; episodes have no home-release
// date or hydrated season counts to resolve.
func (c *Catalog) queryEpisodeCandidates(ctx context.Context, query string, args ...any) ([]core.Title, error) {
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Title
	now := c.now()
	for rows.Next() {
		t := core.Title{Type: core.TypeEpisode, EpisodeOrder: tmdbAired}
		var released int64
		if err := rows.Scan(&t.Key, &t.ShowKey, &t.Season, &t.Episode, &released, &t.Adult, &t.SeasonTitle); err != nil {
			return nil, err
		}
		if released != 0 {
			t.Released = time.Unix(released, 0).UTC()
		}
		t.ParentKey, t.EpisodeAirDate = t.Key.Parent(), t.Released
		if !t.Adult && t.IsReleased(now) {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

// HomeGroupEpisodes reads the committed canonical tree for shows that support
// viewer episode groups. Home can use a partial mirror without fetching seasons.
func (c *Catalog) HomeGroupEpisodes(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]core.Title, error) {
	out := make(map[core.RatingKey][]core.Title, len(shows))
	memoKey := func(show core.RatingKey) string {
		return fmt.Sprintf("catalog:home-group-episodes:%p:%d", c, show)
	}
	var missing []core.RatingKey
	for _, show := range uniqueRatingKeys(shows) {
		if episodes, ok := reqmemo.Lookup[[]core.Title](ctx, memoKey(show)); ok {
			out[show] = episodes
		} else {
			missing = append(missing, show)
		}
	}
	if len(missing) > 0 {
		episodes, err := c.readHomeGroupEpisodes(ctx, missing)
		if err != nil {
			return nil, err
		}
		for _, show := range missing {
			out[show], _ = reqmemo.Do(ctx, memoKey(show), func() ([]core.Title, error) { return episodes[show], nil })
		}
	}
	return out, nil
}

func (c *Catalog) readHomeGroupEpisodes(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]core.Title, error) {
	out := make(map[core.RatingKey][]core.Title, len(shows))
	now := c.now()
	scope, args := c.keyMembership("t.show_key", false, shows)
	dates := c.seasonDates("t", now.Unix())
	query := `SELECT ` + prefixedCols("t") + `,
 CASE WHEN t.type='season' THEN ` + dates.premiere + ` END,
 CASE WHEN t.type='season' THEN ` + dates.eligible + ` END
 FROM catalog_titles t WHERE ` + scope + ` AND
 ((t.type='season' AND t.key<3900000000000000) OR (t.type='episode' AND t.key<5000000000000000 AND t.adult=0))
 ORDER BY t.show_key, t.season, t.episode, t.key`
	type seasonKey struct {
		show   core.RatingKey
		number int
	}
	pinned := make(map[seasonKey]bool)
	if c.playbackPins.Load() != nil {
		for _, pair := range c.pinSnapshot(ctx).seasons {
			pinned[seasonKey{core.RatingKey(pair[0]), int(pair[1])}] = true
		}
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	listable := make(map[seasonKey]bool)
	hasSeasons := make(map[core.RatingKey]bool)
	var episodes []core.Title
	for rows.Next() {
		var premiere, count sql.NullInt64
		record, err := scanTitle(rows, &premiere, &count)
		if err != nil {
			return nil, err
		}
		row := record.t
		if row.Type == core.TypeSeason {
			hasSeasons[row.ShowKey] = true
			key := seasonKey{row.ShowKey, row.Season}
			row.ChildCount = int(count.Int64)
			if premiere.Valid {
				row.Released = time.Unix(premiere.Int64, 0).UTC()
			}
			listable[key] = !row.Adult && (listableSeason(&row, now) || pinned[key])
		} else if row.IsReleased(now) || c.HasPlaybackPin(row.Key) {
			episodes = append(episodes, row)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	kept := episodes[:0]
	for _, row := range episodes {
		if listable[seasonKey{row.ShowKey, row.Season}] || !hasSeasons[row.ShowKey] && !c.TMDBConfigured() {
			kept = append(kept, row)
		}
	}
	if err := c.hydrateTitleFacts(ctx, kept, factsFull); err != nil {
		return nil, err
	}
	for _, row := range kept {
		out[row.ShowKey] = append(out[row.ShowKey], row)
	}
	return out, nil
}
