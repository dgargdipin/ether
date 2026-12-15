package catalog

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// AiredShowEpisodes returns all aired, non-adult episode keys stored for the
// given show keys, using the indexed show/aired columns without network calls
// or full-library scans. A premiered regular season whose episodes are not
// stored yet contributes episodes 1..its published episode count, so a show
// is judged from its season summary before its episode list is loaded. That
// count can include announced episodes of an airing season, which only ever
// keeps a show visible, never hides one early.
func (c *Catalog) AiredShowEpisodes(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]core.RatingKey, error) {
	details, err := c.stepAsideAiredEpisodes(ctx, shows, true)
	out := make(map[core.RatingKey][]core.RatingKey, len(details))
	for show, ep := range details {
		for key := range ep.Aired {
			out[show] = append(out[show], key)
		}
		slices.Sort(out[show])
	}
	return out, err
}

// StepAsideAiredEpisodes reads the current catalogue order and the next known
// release for each requested show. The index revisits those shows at release.
func (c *Catalog) StepAsideAiredEpisodes(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey]core.StepAsideSchedule, error) {
	return c.stepAsideAiredEpisodes(ctx, shows, false)
}

func (c *Catalog) stepAsideAiredEpisodes(ctx context.Context, shows []core.RatingKey, summaryTotal bool) (map[core.RatingKey]core.StepAsideSchedule, error) {
	out := make(map[core.RatingKey]core.StepAsideSchedule, len(shows))
	if c == nil || c.db == nil || len(shows) == 0 {
		return out, nil
	}
	unique := make([]core.RatingKey, 0, len(shows))
	seen := make(map[core.RatingKey]struct{}, len(shows))
	for _, k := range shows {
		if k.Kind() != core.KindShow {
			continue
		}
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			unique = append(unique, k)
		}
	}
	if len(unique) == 0 {
		return out, nil
	}
	now := c.now().Unix()
	const chunk = 200
	for start := 0; start < len(unique); start += chunk {
		part := unique[start:min(start+chunk, len(unique))]
		orders, err := c.readShowOrders(ctx, part)
		if err != nil {
			return nil, err
		}
		scope, args := episodeScope(part, orders)
		rows, err := c.db.QueryContext(ctx, scope+`SELECT e.show_key,e.key,e.season,e.episode,e.air_ts,e.air_date,e.uses_layout`+scopedEpisodeTitles+`
 WHERE t.key=e.key AND t.adult=0 AND e.season>=0 AND e.episode>0`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var showKey, epKey, airTS int64
			var season, episode, usesLayout int
			var airDate string
			if err := rows.Scan(&showKey, &epKey, &season, &episode, &airTS, &airDate, &usesLayout); err != nil {
				rows.Close()
				return nil, err
			}
			sk := core.RatingKey(showKey)
			if usesLayout != 0 {
				airTS = 0
				if date, err := time.Parse(time.DateOnly, airDate); err == nil {
					airTS = date.Unix()
				}
			}
			key := core.RatingKey(epKey)
			if season == 0 && !summaryTotal {
				schedule := out[sk]
				if schedule.Specials == nil {
					schedule.Specials = make(map[core.RatingKey]struct{})
				}
				schedule.Specials[key] = struct{}{}
				out[sk] = schedule
			}
			recordStepAsideAir(out, sk, key, core.EpisodeCoordinate{Season: season, Episode: episode}, airTS, now)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		// Seasons with no stored episodes count their summary's episode
		// total. Two show_key-indexed reads joined here: a correlated
		// NOT EXISTS let SQLite scan every season row (2 minutes on a
		// 50k-title library).
		var keyArgs []any
		for _, key := range part {
			choice := orders[key]
			if choice.order.Source == "" || !providerLayout(&choice.title, choice.order) {
				keyArgs = append(keyArgs, key)
			}
		}
		if len(keyArgs) == 0 {
			continue
		}
		stored := map[[2]int64]bool{}
		rows, err = c.db.QueryContext(ctx, `SELECT DISTINCT show_key, season FROM catalog_titles`+c.indexedBy("catalog_titles_show")+`
WHERE type='episode' AND key<5000000000000000 AND show_key IN (`+placeholders(len(keyArgs))+`)`, keyArgs...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var sk, season int64
			if err := rows.Scan(&sk, &season); err != nil {
				rows.Close()
				return nil, err
			}
			stored[[2]int64{sk, season}] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		rows, err = c.db.QueryContext(ctx, `SELECT show_key, season, child_count, release_known, released_ts FROM catalog_titles`+c.indexedBy("catalog_titles_show_seasons")+`
WHERE type='season' AND key<3900000000000000 AND show_key IN (`+placeholders(len(keyArgs))+`)`, keyArgs...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var showKey, season, count, known, released int64
			if err := rows.Scan(&showKey, &season, &count, &known, &released); err != nil {
				rows.Close()
				return nil, err
			}
			if season <= 0 || season >= 1000 || count <= 0 || known != 1 || stored[[2]int64{showKey, season}] {
				continue
			}
			sk := core.RatingKey(showKey)
			// The premiere proves only that the first episode aired.
			// Step Aside needs an air date before counting further episodes.
			total := 1
			if summaryTotal {
				total = int(min(count, 2000))
			}
			for ep := 1; ep <= total; ep++ {
				recordStepAsideAir(out, sk, core.EpisodeKey(sk.TMDB(), int(season), ep), core.EpisodeCoordinate{Season: int(season), Episode: ep}, released, now)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func recordStepAsideAir(out map[core.RatingKey]core.StepAsideSchedule, show, episode core.RatingKey, coordinate core.EpisodeCoordinate, air, now int64) {
	if air == 0 {
		return
	}
	schedule := out[show]
	if air > now {
		if schedule.Next == 0 || air < schedule.Next {
			schedule.Next = air
		}
	} else {
		if schedule.Aired == nil {
			schedule.Aired = make(core.StepAsideAired)
		}
		schedule.Aired[episode] = coordinate
	}
	out[show] = schedule
}
