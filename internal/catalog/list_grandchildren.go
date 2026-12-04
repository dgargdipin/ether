package catalog

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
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
// StoredGrandchildren, but reads only keys, numbering, release dates and adult flags.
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
	for start := 0; start < len(need); start += 200 {
		if err := c.storedGrandchildren(ctx, need[start:min(start+200, len(need))], gen, minute, out, full); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *Catalog) storedProviderGrandchildren(ctx context.Context, shows []core.RatingKey, out map[core.RatingKey][]core.Title, full bool) ([]core.RatingKey, error) {
	var canonical []core.RatingKey
	shows = uniqueRatingKeys(shows)
	for start := 0; start < len(shows); start += airedManyBatch {
		ids := shows[start:min(start+airedManyBatch, len(shows))]
		chosen, err := c.readShowOrders(ctx, ids)
		if err != nil {
			return nil, err
		}
		var alternate []core.RatingKey
		for _, id := range ids {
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
			continue
		}
		scope, args := episodeScope(alternate, chosen)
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
	}
	return canonical, nil
}

func (c *Catalog) storedGrandchildren(ctx context.Context, shows []core.RatingKey, gen uint64, minute int64, out map[core.RatingKey][]core.Title, full bool) error {
	keys := make([]any, len(shows))
	for i, k := range shows {
		keys[i] = int64(k)
	}
	in := placeholders(len(shows))
	// Get and getShow wait on TMDB for a show without details.
	detailed := map[core.RatingKey]bool{}
	rows, err := c.db.QueryContext(ctx, `SELECT key, detail FROM catalog_titles WHERE type='show' AND key IN (`+in+`)`, keys...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key int64
		var detail int
		if err := rows.Scan(&key, &detail); err != nil {
			rows.Close()
			return err
		}
		detailed[core.RatingKey(key)] = detail != 0
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// seasonsOfShow: hydrated season rows, then listableSeason.
	all, err := c.queryTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='season' AND key<3900000000000000 AND show_key IN (`+in+`) ORDER BY show_key ASC, season ASC`, keys...)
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
	// loadSeasons: which listed seasons it would fetch.
	type mirrored struct{ episodes, pending int }
	have := map[core.RatingKey]map[int]mirrored{}
	rows, err = c.db.QueryContext(ctx, `SELECT show_key,season,COUNT(*),COUNT(CASE WHEN release_known=0 OR released_ts>? THEN 1 END)
		FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='episode' AND key<5000000000000000 AND show_key IN (`+in+`) GROUP BY show_key,season`, append([]any{now.Unix()}, keys...)...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var show int64
		var season int
		var m mirrored
		if err := rows.Scan(&show, &season, &m.episodes, &m.pending); err != nil {
			rows.Close()
			return err
		}
		k := core.RatingKey(show)
		if have[k] == nil {
			have[k] = map[int]mirrored{}
		}
		have[k][season] = m
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	type record struct {
		detailed, fresh bool
		episodes        int
	}
	records := map[core.RatingKey]map[int]record{}
	rows, err = c.db.QueryContext(ctx, `SELECT show_key,season,detail,detail_at,child_count FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='season' AND key<3900000000000000 AND show_key IN (`+in+`)`, keys...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var show int64
		var season, detail, child int
		var detailAt int64
		if err := rows.Scan(&show, &season, &detail, &detailAt, &child); err != nil {
			rows.Close()
			return err
		}
		st := storedTitle{detail: detail != 0}
		if detailAt != 0 {
			st.detailAt = time.Unix(detailAt, 0).UTC()
		}
		k := core.RatingKey(show)
		if records[k] == nil {
			records[k] = map[int]record{}
		}
		records[k][season] = record{detailed: st.detail && detailAt != 0, fresh: c.fresh(&st), episodes: child}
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
	ask := make([]any, 0, len(answer))
	for _, show := range shows {
		if answer[show] {
			ask = append(ask, int64(show))
		}
	}
	query, columns := c.queryTitles, titleCols
	if !full {
		query = c.queryEpisodeCandidates
		columns = "key,show_key,season,episode,released_ts,adult"
	}
	eps, err := query(ctx, `SELECT `+columns+` FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='episode' AND key<5000000000000000 AND show_key IN (`+placeholders(len(ask))+`) ORDER BY show_key ASC, season ASC, episode ASC`, ask...)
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
		if err := rows.Scan(&t.Key, &t.ShowKey, &t.Season, &t.Episode, &released, &t.Adult); err != nil {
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
