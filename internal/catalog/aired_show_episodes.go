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
		// Read summaries and their episode mirrors from the same snapshot.
		// A season header marked detailed is the publication boundary for the
		// canonical mirror. Legacy episodes without a header remain readable.
		rows, err := c.db.QueryContext(ctx, scope+`SELECT e.show_key,e.key,e.season,e.episode,e.air_ts,e.air_date,e.uses_layout,0`+scopedEpisodeTitles+`
 JOIN chosen_orders o ON o.show_key=e.show_key
 LEFT JOIN catalog_titles season ON season.key=e.season_key AND season.type='season' AND o.uses_layout=0
 WHERE t.key=e.key AND t.adult=0 AND e.season>=0 AND e.episode>0
 AND (season.key IS NULL OR season.detail=1 )
 UNION ALL
 SELECT s.show_key,0,s.season,0,s.released_ts,'',0,s.child_count
 FROM chosen_orders o CROSS JOIN catalog_titles s`+c.indexedBy("catalog_titles_show_seasons")+`
 WHERE o.uses_layout=0 AND s.show_key=o.show_key AND s.type='season' AND s.key<3900000000000000
 AND s.detail=0 AND s.season>0 AND s.season<1000 AND s.child_count>0 AND s.release_known=1`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var showKey, epKey, airTS int64
			var season, episode, usesLayout, summaryCount int
			var airDate string
			if err := rows.Scan(&showKey, &epKey, &season, &episode, &airTS, &airDate, &usesLayout, &summaryCount); err != nil {
				rows.Close()
				return nil, err
			}
			sk := core.RatingKey(showKey)
			if summaryCount > 0 {
				// A premiere proves the first episode aired. The legacy tally also
				// includes the announced count until the full mirror is published.
				total := 1
				if summaryCount > 1 && airTS != 0 && airTS <= now {
					schedule := out[sk]
					schedule.Provisional = true
					out[sk] = schedule
				}
				if summaryTotal {
					total = min(summaryCount, 2000)
				}
				for ep := 1; ep <= total; ep++ {
					recordStepAsideAir(out, sk, core.EpisodeKey(sk.TMDB(), season, ep), core.EpisodeCoordinate{Season: season, Episode: ep}, airTS, now)
				}
				continue
			}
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
