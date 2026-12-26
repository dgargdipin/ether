package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

type showOrder struct {
	title core.Title
	order core.EpisodeOrder
}

type resolvingEpisodeDefault struct{}

type requestShowOrders struct {
	mu    sync.Mutex
	byKey map[core.RatingKey]showOrder
}

func (c *Catalog) readShowOrders(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]showOrder, error) {
	keys = uniqueRatingKeys(keys)
	if len(keys) == 0 || !reqmemo.Active(ctx) || ctx.Value(resolvingEpisodeDefault{}) != nil {
		return c.queryShowOrders(ctx, keys)
	}
	// Projection, inherited policy and receipt admission can all ask for the
	// same order. Fetch only misses, in a batch, and keep facts for this read.
	key := fmt.Sprintf("catalog:show-orders:%p:%d:%d:%t:%t", c, c.writeGen.Load(),
		core.CatalogViewerID(ctx), core.CatalogViewerRestricted(ctx), core.DiscoveryRulesWaived(ctx))
	memo, err := reqmemo.Do(ctx, key, func() (*requestShowOrders, error) {
		return &requestShowOrders{byKey: make(map[core.RatingKey]showOrder)}, nil
	})
	if err != nil {
		return nil, err
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	out := make(map[core.RatingKey]showOrder, len(keys))
	var missing []core.RatingKey
	for _, key := range keys {
		if order, ok := memo.byKey[key]; !ok {
			missing = append(missing, key)
		} else if order.title.Key != 0 {
			out[key] = order
		}
	}
	if len(missing) > 0 {
		loaded, err := c.queryShowOrders(ctx, missing)
		if err != nil {
			return nil, err
		}
		for _, key := range missing {
			order, found := loaded[key]
			if found {
				out[key] = order
			}
			if len(memo.byKey) < 4096 {
				memo.byKey[key] = order
			}
		}
	}
	return out, nil
}

func (c *Catalog) queryShowOrders(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]showOrder, error) {
	out := make(map[core.RatingKey]showOrder, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	gen := c.writeGen.Load()
	rows, err := c.readShowOrderRows(ctx, gen, keys)
	if err != nil {
		return nil, err
	}
	if reqmemo.Active(ctx) && c.writeGen.Load() == gen {
		// Point readers still resolve their own library default and provenance.
		// Share only the stored row, including a confirmed absence for a show
		// in the batch. Unreturned shows may exist only as summaries.
		for _, item := range rows {
			var override *core.EpisodeOrder
			if item.hasOverride {
				order := item.order
				override = &order
			}
			_, _ = reqmemo.Do(ctx, c.episodeOrderOverrideKey(gen, item.title.Key), func() (*core.EpisodeOrder, error) {
				return override, nil
			})
		}
	}
	var defaults map[core.RatingKey]EffectiveEpisodeOrder
	batch := c.episodeOrderBatchDefault.Load()
	if batch != nil && ctx.Value(resolvingEpisodeDefault{}) == nil {
		var unresolved []core.Title
		for _, item := range rows {
			if item.order.Source == "" && item.title.ManualType != "show" {
				unresolved = append(unresolved, item.title)
			}
		}
		if len(unresolved) > 0 {
			var err error
			defaults, err = (*batch)(context.WithValue(ctx, resolvingEpisodeDefault{}, true), unresolved)
			if err != nil {
				return nil, err
			}
		}
	}
	for _, item := range rows {
		if item.title.ManualType == "show" {
			item.order = manualAired
		} else if item.order.Source == "" {
			if batch != nil {
				item.order = normalizeLibraryEpisodeOrder(&item.title, defaults[item.title.Key]).LibraryDefault
			} else {
				cfg, err := c.episodeLibraryDefault(ctx, &item.title)
				if err != nil {
					return nil, err
				}
				item.order = cfg.LibraryDefault
			}
		}
		out[item.title.Key] = item.showOrder
	}
	return out, nil
}

func uniqueRatingKeys(keys []core.RatingKey) []core.RatingKey {
	seen := make(map[core.RatingKey]bool, len(keys))
	out := make([]core.RatingKey, 0, len(keys))
	for _, k := range keys {
		if k != 0 && !seen[k] {
			out = append(out, k)
			seen[k] = true
		}
	}
	return out
}

// ProjectEpisodeTitles projects a bounded batch of already loaded titles from
// local data. A child absent from the selected order retains its own identity
// for history and direct playback. Enumeration uses the selected order's rows.
func (c *Catalog) ProjectEpisodeTitles(ctx context.Context, titles []core.Title) error {
	if ctx.Value(resolvingEpisodeDefault{}) != nil {
		return nil
	}
	for i := range titles {
		t := &titles[i]
		if t.Type == core.TypeEpisode && t.ShowKey == 0 && t.Key.Kind() == core.KindEpisode && !t.Key.Allocated() {
			// A legacy packed episode still has a parent to authorize, even
			// when its row lacks the explicit show key.
			t.ShowKey = t.Key.Parent().Parent()
		}
	}
	if !c.canProjectAlternateOrders() {
		for i := range titles {
			t := &titles[i]
			switch t.Type {
			case core.TypeShow:
				t.EpisodeOrder = tmdbAired
				if t.Key.Allocated() && t.IDs.TMDB == 0 && t.IDs.TVDB > 0 {
					t.EpisodeOrder.Source = core.MetadataTVDB
				}
			case core.TypeSeason:
				t.EpisodeOrder, t.ParentKey = tmdbAired, t.ShowKey
			case core.TypeEpisode:
				t.EpisodeOrder, t.ParentKey = tmdbAired, t.Key.Parent()
			}
		}
		return nil
	}
	var shows []core.RatingKey
	for _, t := range titles {
		if t.Type == core.TypeShow {
			shows = append(shows, t.Key)
		}
		if (t.Type == core.TypeEpisode || t.Type == core.TypeSeason) && t.ShowKey != 0 {
			shows = append(shows, t.ShowKey)
		}
	}
	if len(shows) == 0 {
		return nil
	}
	selected, err := c.readShowOrders(ctx, shows)
	if err != nil {
		return err
	}
	incoming := map[core.RatingKey][]int{}
	var alternates []core.RatingKey
	for i := range titles {
		t := &titles[i]
		if t.Type == core.TypeShow {
			choice, ok := selected[t.Key]
			if ok {
				t.EpisodeOrder = choice.order
			} else {
				t.EpisodeOrder = tmdbAired
			}
			continue
		}
		if t.Type != core.TypeSeason && t.Type != core.TypeEpisode {
			continue
		}
		choice, ok := selected[t.ShowKey]
		t.EpisodeOrder = tmdbAired
		if ok {
			t.EpisodeOrder = choice.order
			t.ShowIDs = mergeSourceIDs(choice.title.IDs, t.ShowIDs)
			if t.ManualType == "episode" {
				t.ManualSearch = choice.title.ManualSearch
			}
		}
		if t.Type == core.TypeSeason {
			t.ParentKey = t.ShowKey
		} else {
			if !t.Key.Allocated() {
				t.ParentKey = t.Key.Parent()
			}
		}
		if ok && providerLayout(&choice.title, choice.order) {
			if len(incoming[t.Key]) == 0 {
				alternates = append(alternates, t.Key)
			}
			incoming[t.Key] = append(incoming[t.Key], i)
		}
	}
	if len(alternates) == 0 {
		return nil
	}
	source := ""
	var args []any
	if len(alternates) <= inlineKeyLimit {
		source = "VALUES " + strings.TrimSuffix(strings.Repeat("(CAST(? AS BIGINT),CAST(? AS TEXT),CAST(? AS TEXT)),", len(alternates)), ",")
		args = make([]any, 0, len(alternates)*3)
		for _, key := range alternates {
			order := titles[incoming[key][0]].EpisodeOrder
			args = append(args, key, order.Source, order.Kind)
		}
	} else {
		// Large static playlists and whole-show requests can cross any
		// placeholder batch boundary. Bind the complete work list once.
		plan := make([][3]any, 0, len(alternates))
		for _, key := range alternates {
			order := titles[incoming[key][0]].EpisodeOrder
			plan = append(plan, [3]any{int64(key), order.Source, order.Kind})
		}
		encoded, err := json.Marshal(plan)
		if err != nil {
			return err
		}
		args = []any{string(encoded)}
		source = `SELECT CAST(json_extract(value,'$[0]') AS BIGINT),
			json_extract(value,'$[1]'),json_extract(value,'$[2]') FROM json_each(?)`
		if store.DialectOf(c.db) == store.Postgres {
			source = `SELECT CAST(value->>0 AS BIGINT),value->>1,value->>2
				FROM json_array_elements(CAST(? AS JSON))`
		}
	}
	rows, err := c.db.QueryContext(ctx, episodeProjectionQuery(source), args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var e EpisodeCoordinate
		var date, name, summary, poster, epTitle, epSummary, still, seasonID string
		var count, isSeason, runtime, completeSum, maxAbs int
		var dateLock, runtimeLock core.RatingKey
		if err := rows.Scan(&e.Key, &e.Season, &e.Episode, &e.Absolute, &date, &e.ParentKey, &name, &summary, &poster, &count, &isSeason, &epTitle, &epSummary, &still, &runtime, &seasonID, &dateLock, &runtimeLock, &completeSum, &maxAbs); err != nil {
			rows.Close()
			return err
		}
		e.AirDate = metadataDate(date)
		for _, i := range incoming[e.Key] {
			t := &titles[i]
			if isSeason == 2 {
				e.AirDate = t.EpisodeAirDate
				applyEpisodeCoordinate(t, e)
				t.SeasonTitle = name
			} else if isSeason == 3 {
				t.ChildCount, t.LeafCount = count, count
			} else if isSeason == 1 {
				t.Season, t.SeasonTitle, t.Title, t.Summary, t.PosterPath = e.Season, name, name, summary, poster
				t.ChildCount, t.LeafCount, t.Released = max(count, 0), max(count, 0), e.AirDate
				id, _ := strconv.ParseInt(seasonID, 10, 64)
				switch t.EpisodeOrder.Source {
				case core.MetadataTMDB:
					if id > 0 {
						t.IDs.TMDB = id
					}
				case core.MetadataTVDB:
					if id > 0 {
						t.IDs.TVDB = id
					}
				}
			} else {
				if dateLock != 0 {
					e.AirDate = t.Released
				}
				applyEpisodeCoordinate(t, e)
				t.SeasonTitle = name
				if epTitle != "" {
					t.Title = epTitle
				}
				t.Summary, t.StillPath = epSummary, still
				if runtime > 0 || runtimeLock != 0 {
					t.Runtime = time.Duration(runtime) * time.Minute
				}
			}
			if isSeason == 0 || isSeason == 2 {
				switch {
				case completeSum > 0:
					t.ShowEpisodeCount = max(t.ShowEpisodeCount, completeSum, maxAbs, t.AbsoluteEpisode)
				case t.ShowEpisodeCount > 0:
					t.ShowEpisodeCount = max(t.ShowEpisodeCount, maxAbs, t.AbsoluteEpisode)
				case maxAbs >= 100:
					t.ShowEpisodeCount = maxAbs
				}
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	return nil
}

// episodeProjectionQuery reads the provider-order coordinates for the chosen
// (key, provider, order kind) rows. Each branch starts at chosen and reaches the
// catalogue by key: CROSS JOIN pins that order, because SQLite otherwise walks
// every episode in catalog_titles by type and probes chosen for each one.
func episodeProjectionQuery(source string) string {
	return `WITH chosen(key,provider,order_kind) AS (` + source + `),
 special_orders AS (
  SELECT DISTINCT e.show_key,x.provider,x.order_kind
  FROM chosen x CROSS JOIN catalog_titles e
  WHERE e.key=x.key AND x.provider<>'tmdb' AND e.type IN ('episode','season') AND e.season=0
 ),
 ` + effectiveSpecialsCTE + `,
 special_counts AS (
  SELECT show_key,provider,order_kind,season_key,COUNT(*) AS retained
  FROM effective_specials GROUP BY show_key,provider,order_kind,season_key
 ),
 order_shows AS (
  SELECT DISTINCT e.show_key,x.provider,x.order_kind FROM chosen x CROSS JOIN catalog_order_episodes e WHERE e.episode_key=x.key AND e.provider=x.provider AND e.order_kind=x.order_kind
  UNION
  SELECT DISTINCT e.show_key,o.provider,o.order_kind FROM chosen o CROSS JOIN catalog_titles e WHERE e.key=o.key AND o.provider<>'tmdb' AND e.type='episode' AND e.show_key<>0
 ),
 order_totals AS (
  SELECT o.show_key,o.provider,o.order_kind,
  CASE WHEN EXISTS (SELECT 1 FROM catalog_order_seasons os WHERE os.show_key=o.show_key AND os.provider=o.provider AND os.order_kind=o.order_kind AND os.season>0)
       AND NOT EXISTS (SELECT 1 FROM catalog_order_seasons os WHERE os.show_key=o.show_key AND os.provider=o.provider AND os.order_kind=o.order_kind AND os.season>0 AND os.episode_count<=0)
       THEN COALESCE((SELECT SUM(os.episode_count) FROM catalog_order_seasons os WHERE os.show_key=o.show_key AND os.provider=o.provider AND os.order_kind=o.order_kind AND os.season>0),0)
       ELSE 0 END AS complete_sum,
  COALESCE((SELECT MAX(oe.absolute) FROM catalog_order_episodes oe WHERE oe.show_key=o.show_key AND oe.provider=o.provider AND oe.order_kind=o.order_kind AND oe.season>0),0) AS max_abs
  FROM order_shows o
 )
 SELECT e.episode_key,e.season,e.episode,e.absolute,CASE WHEN d.key IS NOT NULL THEN '' ELSE e.air_date END,s.season_key,s.title,s.summary,s.poster,s.episode_count,0 AS is_season,
 CASE WHEN n.key IS NOT NULL THEN t.title ELSE e.title END,
 CASE WHEN v.key IS NOT NULL THEN t.summary ELSE e.summary END,e.still,
 CASE WHEN r.key IS NOT NULL THEN t.runtime_sec/60 ELSE e.runtime_min END,s.provider_id,
 COALESCE(d.key,0), COALESCE(r.key,0), COALESCE(ot.complete_sum,0), COALESCE(ot.max_abs,0)
 FROM chosen x CROSS JOIN catalog_order_episodes e
 JOIN catalog_order_seasons s ON s.show_key=e.show_key AND s.provider=e.provider AND s.order_kind=e.order_kind AND s.season=e.season
 JOIN catalog_titles t ON t.key=e.episode_key
 LEFT JOIN order_totals ot ON ot.show_key=e.show_key AND ot.provider=e.provider AND ot.order_kind=e.order_kind
 LEFT JOIN catalog_title_overrides d ON d.key=t.key AND d.field='releaseDate'
 LEFT JOIN catalog_title_overrides n ON n.key=t.key AND n.field='title'
 LEFT JOIN catalog_title_overrides v ON v.key=t.key AND v.field='summary'
 LEFT JOIN catalog_title_overrides r ON r.key=t.key AND r.field='runtimeMinutes'
 WHERE e.episode_key=x.key AND e.provider=x.provider AND e.order_kind=x.order_kind
 UNION ALL
 SELECT s.season_key,s.season,0,0,s.air_date,s.season_key,s.title,s.summary,s.poster,
 CASE WHEN s.episode_count<0 THEN 0 ELSE s.episode_count END + COALESCE(m.retained,0),1,'','','',0,s.provider_id,0,0,0,0
 FROM chosen x CROSS JOIN catalog_order_seasons s
 LEFT JOIN special_counts m ON s.season=0 AND m.show_key=s.show_key AND m.provider=s.provider AND m.order_kind=s.order_kind
 WHERE s.season_key=x.key AND s.provider=x.provider AND s.order_kind=x.order_kind
 UNION ALL
 SELECT m.season_key,0,0,0,'',m.season_key,'','','',m.retained,3,'','','',0,'',0,0,0,0
 FROM chosen x CROSS JOIN special_counts m
 WHERE m.season_key=x.key AND m.provider=x.provider AND m.order_kind=x.order_kind
 AND NOT EXISTS (SELECT 1 FROM catalog_order_seasons s WHERE s.show_key=m.show_key AND s.provider=m.provider AND s.order_kind=m.order_kind AND s.season=0)
 UNION ALL
 SELECT m.key,0,m.episode,0,'',
 m.season_key,COALESCE(s.title,e.season_title),'','',0,2,'','','',0,'',0,0,COALESCE(ot.complete_sum,0),COALESCE(ot.max_abs,0)
 FROM chosen o CROSS JOIN catalog_titles e
 JOIN effective_specials m ON m.key=e.key AND m.show_key=e.show_key AND m.provider=o.provider AND m.order_kind=o.order_kind
 LEFT JOIN order_totals ot ON ot.show_key=m.show_key AND ot.provider=m.provider AND ot.order_kind=m.order_kind
 LEFT JOIN catalog_order_seasons s ON s.show_key=m.show_key AND s.provider=m.provider AND s.order_kind=m.order_kind AND s.season=0
 WHERE e.key=o.key`
}

func applyEpisodeCoordinate(t *core.Title, e EpisodeCoordinate) {
	t.Season, t.Episode = e.Season, e.Episode
	// Absolute numbering identifies the underlying episode, not its display
	// coordinate. Some provider orders (including TVDB official) omit it, so
	// keep the canonical value hydration already established in that case.
	if e.Absolute > 0 {
		t.AbsoluteEpisode = e.Absolute
	}
	t.ParentKey, t.EpisodeAirDate = e.ParentKey, e.AirDate
}

func (c *Catalog) projectSingle(ctx context.Context, t *core.Title) error {
	one := []core.Title{*t}
	if err := c.ProjectEpisodeTitles(ctx, one); err != nil {
		return err
	}
	*t = one[0]
	return nil
}

func (c *Catalog) orderForParent(ctx context.Context, key core.RatingKey) (*core.Title, *core.Title, core.EpisodeOrder, error) {
	if key.Kind() != core.KindShow && key.Kind() != core.KindSeason && key.Kind() != core.KindEpisode {
		return nil, nil, core.EpisodeOrder{}, nil
	}
	var parent *core.Title
	showKey := key
	if key.Kind() != core.KindShow {
		row, err := c.loadByKey(ctx, key)
		if err == nil {
			parent, showKey = &row.t, row.t.ShowKey
		} else if !errors.Is(err, core.ErrNotFound) {
			return nil, nil, core.EpisodeOrder{}, err
		} else if !key.Allocated() {
			showKey = core.ShowKey(key.TMDB())
		}
	}
	show, err := c.storedTitle(ctx, showKey)
	if errors.Is(err, core.ErrNotFound) {
		return parent, nil, tmdbAired, nil
	}
	if err != nil {
		return nil, nil, core.EpisodeOrder{}, err
	}
	// Parent reads use the same guard as batch projection. In a catalogue
	// without stored alternate orders, only the library default can apply.
	if !c.canProjectAlternateOrders() {
		selected, err := c.episodeLibraryDefault(ctx, show)
		return parent, show, selected.LibraryDefault, err
	}
	effective, err := c.effectiveEpisodeOrder(ctx, show)
	return parent, show, effective.Order, err
}

func (c *Catalog) orderSeasonByKey(ctx context.Context, show core.RatingKey, order core.EpisodeOrder, key core.RatingKey) (orderSeason, error) {
	var season orderSeason
	err := c.db.QueryRowContext(ctx, `SELECT season,season_key,title,summary,poster,air_date,episode_count,fetched_at,provider_id
 FROM catalog_order_seasons WHERE show_key=? AND provider=? AND order_kind=? AND season_key=? LIMIT 1`, show, order.Source, order.Kind, key).
		Scan(&season.Season, &season.key, &season.Title, &season.Summary, &season.PosterPath, &season.AirDate, &season.EpisodeCount, &season.fetched, &season.Ref.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return season, core.ErrNotFound
	}
	return season, err
}

// A complete list uses the actual filtered total as its page size.
const allOrderedEpisodes = 0

func (c *Catalog) orderedEpisodePage(ctx context.Context, show *core.Title, order core.EpisodeOrder, season, offset, limit int, scheduled bool) (core.Page, error) {
	out := core.Page{Items: []core.Title{}}
	now := c.now()
	date := now.UTC().Format(time.DateOnly)
	scope, args := episodeScope([]core.RatingKey{show.Key}, map[core.RatingKey]showOrder{show.Key: {title: *show, order: order}})
	var filter string
	if season >= 0 {
		filter = " AND e.season=?"
		args = append(args, season)
	}
	dateFilter := scopedAired
	if scheduled {
		dateFilter = scopedAirAfter
	} else {
		dateFilter = c.orPlaybackPin(ctx, "t", dateFilter)
	}
	q := scopedEpisodeTitles + ` WHERE t.key=e.key AND t.adult=0` + filter + ` AND ` + dateFilter
	args = append(args, now.Unix(), date)
	if err := c.db.QueryRowContext(ctx, scope+`SELECT count(*)`+q, args...).Scan(&out.Total); err != nil {
		return out, err
	}
	if offset >= out.Total {
		return out, nil
	}
	if limit == allOrderedEpisodes {
		limit = out.Total - offset
	}
	args = append(args, limit, offset)
	items, err := c.scanTitleKeys(ctx, scope+`SELECT `+prefixedCols("t")+q+` ORDER BY e.season,e.episode,e.key LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return out, err
	}
	if err := c.hydrateSlice(ctx, items); err != nil {
		return out, err
	}
	if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
		return out, err
	}
	out.Items = items
	return out, nil
}

func selectedEpisodeReleased(t *core.Title, now time.Time) bool {
	if t.Type == core.TypeEpisode && !t.EpisodeAirDate.IsZero() {
		return t.IsReleased(now) || !t.EpisodeAirDate.After(now)
	}
	return t.IsReleased(now)
}
