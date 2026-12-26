package catalog

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const deckPremiereEntity = "2000000000000000+(key-4000000000000000)/10000000"
const deckPremierePredicate = "type='episode' AND release_known=1 AND key%10000=1 AND (key/10000)%1000>1"

func init() {
	const component = "catalog_plex_deck_window"
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, `
CREATE INDEX plex_deck_premieres ON catalog_titles(released_ts,key)
 WHERE type='episode' AND release_known=1 AND key%10000=1 AND (key/10000)%1000>1;
`)
	store.Register(component, 2, `
DROP INDEX plex_deck_premieres;
CREATE INDEX plex_deck_premieres_by_entity ON catalog_titles((`+deckPremiereEntity+`),released_ts)
 WHERE `+deckPremierePredicate+`;
`)
	store.Register("catalog_plex_shelf_order", 1, `CREATE INDEX catalog_plex_shelf_order ON catalog_titles(type,released_ts DESC,key ASC); CREATE INDEX catalog_plex_show_order ON catalog_titles(show_key,key);`)
}

// RecentPage merges independently indexed movie and episode streams in SQL.
// Only the requested page is hydrated; totals use the catalogue's count cache.
func (c *Catalog) RecentPage(ctx context.Context, q core.BrowseQuery, kinds []core.MediaType) (core.Page, error) {
	movieOpt, episodeOpt := q.Filter.MovieFilter, q.Filter.EpisodeFilter
	q.Filter.MovieFilter, q.Filter.EpisodeFilter = nil, nil
	limit := min(max(q.Limit, 1), 10000)
	if q.Limit == 0 {
		limit = 0
	}
	offset := max(q.Offset, 0)
	branchLimit := min(offset, math.MaxInt-limit) + limit
	if limit == 0 {
		branchLimit = 0
	}
	var branches []string
	var args []any
	total := 0
	for _, kind := range kinds {
		f := q.Filter
		if kind == core.TypeMovie && movieOpt != nil {
			f = *movieOpt
			f.MovieFilter, f.EpisodeFilter = nil, nil
		} else if kind == core.TypeEpisode && episodeOpt != nil {
			f = *episodeOpt
			f.MovieFilter, f.EpisodeFilter = nil, nil
		}
		f.Type = kind
		f = c.viewerPaging(ctx, f)
		counted, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Sort: core.SortAdded, Desc: true, Limit: 1})
		if err != nil {
			return core.Page{}, err
		}
		total += counted.Total
		var where string
		var a []any
		if kind == core.TypeEpisode {
			where, a, err = c.storedEpisodesProbeWhere(ctx, f)
			branches = append(branches, `SELECT key,stamp FROM (SELECT e.key AS key,e.released_ts AS stamp FROM catalog_titles e`+c.arrIndexHint(f)+` WHERE `+where+` ORDER BY e.released_ts DESC,e.key ASC LIMIT ?) recent_ep`)
		} else {
			where, a, err = c.browseWhere(ctx, f)
			branches = append(branches, `SELECT key,stamp FROM (SELECT t.key AS key,t.released_ts AS stamp FROM catalog_titles t`+c.arrIndexHint(f)+` WHERE `+where+` ORDER BY t.released_ts DESC,t.key ASC LIMIT ?) recent_title`)
		}
		if err != nil {
			return core.Page{}, err
		}
		args = append(args, a...)
		args = append(args, branchLimit)
	}
	if len(branches) == 0 {
		return core.Page{}, nil
	}
	args = append(args, limit, offset)
	keys := `SELECT key,stamp FROM (` + strings.Join(branches, ` UNION ALL `) + `) recent ORDER BY stamp DESC,key ASC LIMIT ? OFFSET ?`
	rows, err := c.queryTitles(ctx, `SELECT `+prefixedCols("t")+` FROM (`+keys+`) page JOIN catalog_titles t ON t.key=page.key ORDER BY page.stamp DESC,t.key ASC`, args...)
	return core.Page{Items: rows, Total: total}, err
}

// continueFinishedSQL mirrors the watch-state eligibility rule for
// catalogue queries that select and page resume candidates in SQL.
func continueFinishedSQL(alias string) string {
	return fmt.Sprintf("(%[1]s.view_count>0 OR (%[1]s.duration_ns>0 AND %[1]s.view_offset_ns >= %[2]g*%[1]s.duration_ns))", alias, core.WatchedThreshold)
}

// PlexOnDeckPage starts with the viewer's indexed watch rows, chooses one
// candidate per show, applies catalogue policy, and pages before hydration.
func (c *Catalog) PlexOnDeckPage(ctx context.Context, uid int64, offset, limit int, f core.Filter, episodesOnly bool) (core.WatchPage, error) {
	return c.OnDeckPageSince(ctx, uid, offset, limit, f, episodesOnly, time.Time{})
}

// OnDeckPageSince is PlexOnDeckPage within a window (PMS's
// OnDeckWindow): a show or movie last watched before since is left out,
// except a season premiere (episode 1 of a season after the first) that
// aired since then. A zero since keeps every row.
func (c *Catalog) OnDeckPageSince(ctx context.Context, uid int64, offset, limit int, f core.Filter, episodesOnly bool, since time.Time) (core.WatchPage, error) {
	if episodesOnly && f.Type == core.TypeMovie {
		return core.WatchPage{}, nil
	}
	movieOpt, episodeOpt := f.MovieFilter, f.EpisodeFilter
	f.MovieFilter, f.EpisodeFilter = nil, nil
	movie := f
	if movieOpt != nil {
		movie = *movieOpt
		movie.MovieFilter, movie.EpisodeFilter = nil, nil
	}
	movie.Type = core.TypeMovie
	movie = c.viewerPaging(ctx, movie)
	mw, ma, err := c.browseWhere(ctx, movie)
	if err != nil {
		return core.WatchPage{}, err
	}
	episode := f
	if episodeOpt != nil {
		episode = *episodeOpt
		episode.MovieFilter, episode.EpisodeFilter = nil, nil
	}
	episode.Type = core.TypeEpisode
	episode = c.viewerPaging(ctx, episode)
	ew, ea, err := c.storedEpisodesWhere(ctx, episode)
	if err != nil {
		return core.WatchPage{}, err
	}
	// The viewer's watch rows are partitioned by entity: a movie is its own
	// key, an episode belongs to its show.
	entityOf := store.LegacyWatchEntitySQL("w.rating_key")
	// A movie is its own entity, and the deck keeps a movie only while it
	// can be resumed (chosen below), so only partly watched movies are
	// read. A viewer's finished movies, usually most of the history, never
	// reach the visibility probes.
	const watchable = `((w.rating_key>=1000000000000000 AND w.rating_key<2000000000000000 AND w.view_offset_ns>0) OR (w.rating_key>=4000000000000000 AND w.rating_key<5000000000000000 AND (w.view_offset_ns>0 OR w.view_count>0)))`
	// An OFFSET keeps each EXISTS a per-row key probe on PostgreSQL, which
	// otherwise may hash it: read every browsable movie and every episode
	// of the catalogue once per request. SQLite probes by key either way and
	// needs the LIMIT to accept the OFFSET.
	visible := `(EXISTS(SELECT 1 FROM catalog_titles t WHERE t.key=w.rating_key AND ` + mw + ` LIMIT 1 OFFSET 0) OR EXISTS(SELECT 1 FROM catalog_titles e CROSS JOIN catalog_titles t WHERE e.key=w.rating_key AND t.key=e.show_key AND ` + ew + ` LIMIT 1 OFFSET 0))`
	visibleArgs := append(append([]any{}, ma...), ea...)
	var active string
	var args []any
	if since.IsZero() {
		active = `WITH active AS (
 SELECT w.*,` + entityOf + ` AS entity FROM state_watch w WHERE w.user_id=? AND ` + watchable + ` AND ` + visible + `
)`
		args = append([]any{uid}, visibleArgs...)
	} else {
		// Drive the window from the viewer's watch index. Each row belongs to
		// a candidate entity if it or a sibling has an undated/recent view, or
		// if the entity has a recent premiere. Probe those indexes directly
		// instead of materializing and sorting the older entity set.
		sibling := `SELECT 1 FROM state_watch sibling` + c.indexedBy("plex_deck_watch_entity_time") + `
   WHERE sibling.user_id=? AND (` + store.LegacyWatchEntitySQL("sibling.rating_key") + `)=(` + entityOf + `)
    AND (sibling.view_offset_ns>0 OR sibling.view_count>0)
    AND sibling.rating_key>=4000000000000000 AND sibling.rating_key<5000000000000000`
		active = `WITH active AS (
 SELECT w.*,` + entityOf + ` AS entity FROM state_watch w
 WHERE w.user_id=? AND ` + watchable + ` AND (
  w.last_viewed_at<=0 OR w.last_viewed_at>=?
  OR EXISTS(SELECT 1 FROM catalog_titles` + c.indexedBy("plex_deck_premieres_by_entity") + `
   WHERE (` + deckPremiereEntity + `)= (` + entityOf + `) AND released_ts>=? AND ` + deckPremierePredicate + ` LIMIT 1 OFFSET 0)
  OR (w.rating_key>=4000000000000000 AND (
   EXISTS(` + sibling + ` AND sibling.last_viewed_at<=0 LIMIT 1 OFFSET 0)
   OR EXISTS(` + sibling + ` AND sibling.last_viewed_at>=? LIMIT 1 OFFSET 0)))
 ) AND ` + visible + `
)`
		args = append([]any{uid, since.UnixNano(), since.Unix(), uid, uid, since.UnixNano()}, visibleArgs...)
	}
	resumable := "view_offset_ns>0 AND NOT " + continueFinishedSQL("active")
	rest := `, ranked AS (
 SELECT active.*,(` + resumable + `) AS resumable,
 ROW_NUMBER() OVER(PARTITION BY entity ORDER BY CASE WHEN ` + resumable + ` THEN 0 ELSE 1 END,last_viewed_at DESC,
 CASE WHEN ` + resumable + ` THEN updated_at ELSE 0 END DESC,rating_key DESC) AS n,
 MAX(last_viewed_at) OVER(PARTITION BY entity) AS latest
 FROM active
), chosen AS MATERIALIZED (
 SELECT CASE WHEN entity<2000000000000000 OR resumable THEN rating_key ELSE (
 SELECT e.key FROM catalog_titles e` + c.indexedBy("catalog_plex_show_order") + ` CROSS JOIN catalog_titles t WHERE t.key=e.show_key AND e.show_key=ranked.entity AND e.type='episode' AND e.season>0 AND e.episode>0 AND e.key>ranked.rating_key
 AND (e.release_known=0 OR e.released_ts<=?)
 AND NOT EXISTS(SELECT 1 FROM state_watch watched WHERE watched.user_id=? AND watched.rating_key=e.key AND ` + continueFinishedSQL("watched") + `)
 AND /*nextVisible*/ ORDER BY e.key LIMIT 1) END AS key,last_viewed_at AS stamp,updated_at AS updated,entity,latest
 FROM ranked WHERE n=1 AND (entity>=2000000000000000 OR resumable)
 AND NOT EXISTS(SELECT 1 FROM state_continue_hidden hidden WHERE hidden.user_id=? AND hidden.item_key=ranked.entity)
 AND NOT EXISTS(SELECT 1 FROM personalize_discovery_hidden hidden WHERE hidden.user_id=? AND hidden.item_key=ranked.entity)
)`
	branches := []string{}
	args = append(args, c.now().Unix(), uid)
	args = append(args, ea...)
	args = append(args, uid)
	personalArgIndex := len(args)
	args = append(args, uid)
	head := active + rest
	deck := "chosen"
	if !since.IsZero() {
		// The show's latest view of any episode (a movie's own) dates it;
		// an undated view (an import) is not known to be old. A premiere is
		// probed by key only for rows outside the window.
		head += `, windowed AS MATERIALIZED (
 SELECT chosen.* FROM chosen WHERE chosen.latest>=? OR chosen.latest<=0
 OR EXISTS(SELECT 1 FROM catalog_titles p WHERE p.key=chosen.key AND p.type='episode' AND p.episode=1 AND p.season>1 AND p.released_ts>=? LIMIT 1 OFFSET 0)
)`
		args = append(args, since.UnixNano(), since.Unix())
		deck = "windowed"
	}
	if !episodesOnly && f.Type != core.TypeEpisode {
		branches = append(branches, `SELECT `+deck+`.key,`+deck+`.stamp,`+deck+`.updated FROM `+deck+` CROSS JOIN catalog_titles t WHERE t.key=`+deck+`.key AND `+mw)
		args = append(args, ma...)
	}
	if f.Type != core.TypeMovie {
		branches = append(branches, `SELECT `+deck+`.key,`+deck+`.stamp,`+deck+`.updated FROM `+deck+` CROSS JOIN catalog_titles e CROSS JOIN catalog_titles t WHERE e.key=`+deck+`.key AND t.key=e.show_key AND e.type='episode' AND `+ew)
		args = append(args, ea...)
	}
	prefix := head + `, qualified AS (` + strings.Join(branches, ` UNION ALL `) + `) `
	prefix = strings.Replace(prefix, "/*nextVisible*/", ew, 1)
	var personal bool
	schemaQuery := `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='personalize_discovery_hidden')`
	if store.DialectOf(c.db) == store.Postgres {
		schemaQuery = `SELECT to_regclass('personalize_discovery_hidden') IS NOT NULL`
	}
	if err := c.db.QueryRowContext(ctx, schemaQuery).Scan(&personal); err != nil {
		return core.WatchPage{}, err
	}
	if !personal {
		prefix = strings.Replace(prefix, ` AND NOT EXISTS(SELECT 1 FROM personalize_discovery_hidden hidden WHERE hidden.user_id=? AND hidden.item_key=ranked.entity)`, "", 1)
		args = append(args[:personalArgIndex], args[personalArgIndex+1:]...)
	}
	// The CTE walks the viewer's watch rows and dominates the request, so
	// it runs once: the page's clocks carry the total (COUNT(*) OVER() is
	// taken before LIMIT), and the page is hydrated by key.
	countArgs := args
	args = append(append([]any{}, args...), min(max(limit, 0), 10000), max(offset, 0))
	clocks, err := c.db.QueryContext(ctx, prefix+`SELECT key,stamp,updated,COUNT(*) OVER() FROM qualified ORDER BY stamp DESC,key ASC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return core.WatchPage{}, err
	}
	total := -1
	var keys []any
	at := map[core.RatingKey]int{}
	anchors := map[core.RatingKey]core.WatchStatus{}
	for clocks.Next() {
		var key core.RatingKey
		var stamp, updated int64
		if err := clocks.Scan(&key, &stamp, &updated, &total); err != nil {
			clocks.Close()
			return core.WatchPage{}, err
		}
		anchor := core.WatchStatus{Key: key}
		if stamp > 0 {
			anchor.LastViewedAt = time.Unix(0, stamp)
		}
		if updated > 0 {
			anchor.UpdatedAt = time.Unix(0, updated)
		}
		anchors[key] = anchor
		at[key] = len(keys)
		keys = append(keys, int64(key))
	}
	if err := clocks.Err(); err != nil {
		clocks.Close()
		return core.WatchPage{}, err
	}
	clocks.Close()
	if total < 0 {
		// An empty page (offset past the end, or no limit) has no row to
		// carry the total.
		if err := c.db.QueryRowContext(ctx, prefix+`SELECT COUNT(*) FROM qualified`, countArgs...).Scan(&total); err != nil {
			return core.WatchPage{}, err
		}
	}
	var rows []core.Title
	if len(keys) > 0 {
		member, args := c.jsonHydrationKeys(keys)
		rows, err = c.queryTitles(ctx, `SELECT `+prefixedCols("t")+` FROM catalog_titles t WHERE t.key IN (`+member+`)`, args...)
		slices.SortFunc(rows, func(a, b core.Title) int { return at[a.Key] - at[b.Key] })
	}
	return core.WatchPage{Page: core.Page{Items: rows, Total: total}, Anchors: anchors}, err
}
