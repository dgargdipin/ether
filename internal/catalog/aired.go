package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Adult is non-null. The extra predicate reserves this index for the
	// tally instead of changing the planner's other episode queries.
	store.Register("catalog_aired_counts", 1, `CREATE INDEX IF NOT EXISTS catalog_titles_episode_counts
		ON catalog_titles(show_key, season, release_known, released_ts, adult) WHERE type='episode' AND adult IS NOT NULL;`)
}

type deferAiredCountsKey struct{}

type airedSeasonID struct {
	show   core.RatingKey
	season int
}

type showAired struct{ seasons, episodes int }

type airedResult struct {
	seasons map[airedSeasonID]seasonAired
	shows   map[core.RatingKey]showAired
}

type airedCacheKey struct {
	show       core.RatingKey
	generation uint64
	minute     int64
}

type airedShowSnapshot struct {
	total    showAired
	found    bool
	bySeason map[int]seasonAired
}

func newAiredCache() *lru.Cache[airedCacheKey, airedShowSnapshot] {
	return lru.New(lru.Options[airedCacheKey, airedShowSnapshot]{
		MaxEntries: 4096,
		MaxCost:    8 << 20,
		Cost: func(_ airedCacheKey, snapshot airedShowSnapshot) int64 {
			return 128 + int64(len(snapshot.bySeason))*80
		},
	})
}

type airedMemo struct {
	now     time.Time
	mu      sync.Mutex
	loaded  map[core.RatingKey]bool
	seasons map[airedSeasonID]seasonAired
	shows   map[core.RatingKey]showAired
}

type seasonAired struct {
	date     sql.NullInt64
	added    sql.NullInt64
	eligible int
}

// applyAiredCounts replaces the child and leaf counts of shows and seasons,
// which TMDB reports including announced but unaired episodes, with the
// episodes viewers can actually list and play. It is applied when titles are
// read rather than stored, so an episode moves into the counts the moment
// its air date passes, without waiting for a refresh. A show the mirror
// holds no seasons for keeps its stored counts.
func applyAiredCounts(ctx context.Context, db *sql.DB, now time.Time, items []*core.Title, c *Catalog, generation uint64) error {
	if deferred, _ := ctx.Value(deferAiredCountsKey{}).(bool); deferred {
		return nil
	}
	var showKeys []core.RatingKey
	seen := map[core.RatingKey]bool{}
	for _, t := range items {
		var show core.RatingKey
		switch t.Type {
		case core.TypeShow:
			show = t.Key
		case core.TypeSeason:
			show = t.ShowKey
			if show == 0 && !t.Key.Allocated() {
				show = core.ShowKey(t.Key.TMDB())
			}
		default:
			continue
		}
		if show.Kind() == core.KindShow && !seen[show] {
			seen[show] = true
			showKeys = append(showKeys, show)
		}
	}
	if len(showKeys) == 0 {
		return nil
	}
	sort.Slice(showKeys, func(i, j int) bool { return showKeys[i] < showKeys[j] })
	load := func(now time.Time, keys []core.RatingKey) (airedResult, error) {
		if c == nil {
			return queryAiredCounts(ctx, db, store.CatalogueReader(ctx, db), now, keys, nil)
		}
		return c.loadAiredCounts(ctx, now, keys, generation)
	}

	// The same show is hydrated through several rows on home, queue and postplay
	// requests with overlapping subsets of shows. Share tallies per show for
	// this short-lived request read so subsets never repeat the season/episode scans.
	if reqmemo.Active(ctx) {
		memo, err := reqmemo.Do(ctx, fmt.Sprintf("catalog:aired-memo:%p:%v", db, generation), func() (*airedMemo, error) {
			return &airedMemo{
				now:     now,
				loaded:  map[core.RatingKey]bool{},
				seasons: map[airedSeasonID]seasonAired{},
				shows:   map[core.RatingKey]showAired{},
			}, nil
		})
		if err != nil {
			return err
		}
		var missing []core.RatingKey
		memo.mu.Lock()
		for _, k := range showKeys {
			if !memo.loaded[k] {
				missing = append(missing, k)
			}
		}
		memo.mu.Unlock()
		var res airedResult
		if len(missing) > 0 {
			res, err = load(memo.now, missing)
			if err != nil {
				return err
			}
		}
		memo.mu.Lock()
		for _, k := range missing {
			memo.loaded[k] = true
		}
		for id, s := range res.seasons {
			memo.seasons[id] = s
		}
		for k, sh := range res.shows {
			memo.shows[k] = sh
		}
		applyAiredResult(items, memo.seasons, memo.shows)
		memo.mu.Unlock()
		return nil
	}

	res, err := load(now, showKeys)
	if err != nil {
		return err
	}
	applyAiredResult(items, res.seasons, res.shows)
	return nil
}

// Share committed counts by show across sections, recommendations and Next
// Up. Air dates stay exact to the second and a write invalidates the facts.
// A cache miss gets its own indexed read and never waits for another build.
func (c *Catalog) loadAiredCounts(ctx context.Context, now time.Time, keys []core.RatingKey, generation uint64) (airedResult, error) {
	reader := c.metadataReader(ctx)
	if c.airedCache == nil {
		return queryAiredCounts(ctx, c.db, reader, now, keys, c.indexedBy)
	}
	minute := now.Unix() / 60
	var missing []core.RatingKey
	cached := make(map[core.RatingKey]airedShowSnapshot, len(keys))
	c.cacheMu.Lock()
	for _, show := range keys {
		if snapshot, ok := c.airedCache.Get(airedCacheKey{show, generation, minute}); ok {
			cached[show] = snapshot
		} else {
			missing = append(missing, show)
		}
	}
	c.cacheMu.Unlock()
	res := airedResult{seasons: make(map[airedSeasonID]seasonAired), shows: make(map[core.RatingKey]showAired)}
	if len(missing) != 0 {
		var err error
		res, err = queryAiredCounts(ctx, c.db, reader, now, missing, c.indexedBy)
		if err != nil {
			return airedResult{}, err
		}
		if c.WriteGeneration() == generation {
			seasons := make(map[core.RatingKey]map[int]seasonAired, len(missing))
			for id, facts := range res.seasons {
				if seasons[id.show] == nil {
					seasons[id.show] = make(map[int]seasonAired)
				}
				seasons[id.show][id.season] = facts
			}
			c.cacheMu.Lock()
			for _, show := range missing {
				total, found := res.shows[show]
				c.airedCache.Add(airedCacheKey{show, generation, minute}, airedShowSnapshot{total, found, seasons[show]})
			}
			c.cacheMu.Unlock()
		}
	}
	for show, snapshot := range cached {
		if snapshot.found {
			res.shows[show] = snapshot.total
		}
		for season, facts := range snapshot.bySeason {
			res.seasons[airedSeasonID{show, season}] = facts
		}
	}
	return res, nil
}

func queryAiredCounts(ctx context.Context, db, reader *sql.DB, now time.Time, showKeys []core.RatingKey, indexedBy func(string) string) (airedResult, error) {
	showFilter, showArgs := ratingKeyMembership(db, "s.show_key", false, showKeys)
	var seasonHint, episodeHint, airedHint string
	if indexedBy != nil {
		// A date-leading SQLite index can walk almost the entire catalogue
		// for each season with few or no matching episodes. Seek each show
		// and season first, just as the PostgreSQL branch does below.
		seasonHint = indexedBy("catalog_titles_show_seasons")
		episodeHint = indexedBy("catalog_titles_show")
		airedHint = indexedBy("catalog_titles_episode_counts")
	}
	dates := seasonDates("s", now.Unix(), episodeHint, airedHint)
	seasonSQL := "SELECT s.show_key,s.season," + dates.premiere + "," + dates.added + "," + dates.eligible +
		" FROM catalog_titles s" + seasonHint + " WHERE s.type='season' AND " + showFilter
	if store.DialectOf(db) == store.Postgres {
		// Aggregate counts avoid walking each aired episode. The date
		// projections still use the indexed first and last episode ranges.
		eligible := `CASE WHEN s.release_known=1 AND s.released_ts>? THEN 0
			WHEN counts.total IS NULL OR counts.total=0 THEN CASE WHEN s.release_known=1 THEN s.child_count ELSE 0 END
			WHEN counts.known=0 THEN 0
			ELSE counts.known-(SELECT COUNT(*) FROM catalog_titles upcoming
				WHERE upcoming.show_key=s.show_key AND upcoming.season=s.season
				AND upcoming.type='episode' AND upcoming.adult=0 AND upcoming.release_known=1 AND upcoming.released_ts>?) END`
		seasonSQL = "SELECT s.show_key,s.season," + dates.premiere + "," + dates.added + "," + eligible +
			" FROM " + pgKeySource + ` CROSS JOIN LATERAL (
				SELECT show_key,season,release_known,released_ts,child_count FROM catalog_titles
				WHERE type='season' AND show_key=keys.key OFFSET 0
			) s LEFT JOIN LATERAL (
				SELECT total,known FROM catalog_season_episode_counts
				WHERE show_key=s.show_key AND season=s.season OFFSET 0
			) counts ON TRUE`
		showArgs = []any{now.Unix(), now.Unix(), ratingKeyJSON(showKeys)}
	}
	seasons := map[airedSeasonID]seasonAired{}
	hasSeasonRows := map[core.RatingKey]bool{}
	shows := map[core.RatingKey]showAired{}
	add := func(show core.RatingKey, season int, value seasonAired) {
		if !episodeKeyFits(season, 0) {
			return
		}
		seasons[airedSeasonID{show, season}] = value
		sh := shows[show]
		// TMDB show totals count regular seasons only.
		if value.eligible > 0 && season > 0 {
			sh.seasons++
			sh.episodes += value.eligible
		}
		shows[show] = sh
	}
	rows, err := store.QueryRead(ctx, reader, seasonSQL, showArgs...)
	if err != nil {
		return airedResult{}, err
	}
	for rows.Next() {
		var show core.RatingKey
		var season int
		var value seasonAired
		if err := rows.Scan(&show, &season, &value.date, &value.added, &value.eligible); err != nil {
			rows.Close()
			return airedResult{}, err
		}
		hasSeasonRows[show] = true
		add(show, season, value)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return airedResult{}, err
	}

	// Titles mirrored before their season summaries still expose virtual seasons.
	var missing []core.RatingKey
	for _, show := range showKeys {
		if !hasSeasonRows[show] {
			missing = append(missing, show)
		}
	}
	if len(missing) != 0 {
		filter, args := ratingKeyMembership(db, "show_key", false, missing)
		typeCol := "type"
		if airedHint == "" {
			typeCol = airedTypeColumn(db)
		}
		rows, err := store.QueryRead(ctx, reader, `SELECT show_key, season, MIN(released_ts), MAX(released_ts), COUNT(*)
			FROM catalog_titles`+airedHint+` WHERE `+typeCol+`='episode' AND adult IS NOT NULL AND adult=0 AND release_known=1 AND released_ts<=? AND `+filter+
			` GROUP BY show_key,season`, append([]any{now.Unix()}, args...)...)
		if err != nil {
			return airedResult{}, err
		}
		defer rows.Close()
		for rows.Next() {
			var show core.RatingKey
			var season int
			var value seasonAired
			if err := rows.Scan(&show, &season, &value.date, &value.added, &value.eligible); err != nil {
				return airedResult{}, err
			}
			add(show, season, value)
		}
		if err := rows.Err(); err != nil {
			return airedResult{}, err
		}
	}
	return airedResult{seasons: seasons, shows: shows}, nil
}

func applyAiredResult(items []*core.Title, seasons map[airedSeasonID]seasonAired, shows map[core.RatingKey]showAired) {
	for _, t := range items {
		switch t.Type {
		case core.TypeShow:
			if sh, ok := shows[t.Key]; ok {
				t.ChildCount, t.LeafCount = sh.seasons, sh.episodes
			}
		case core.TypeSeason:
			show, season := t.ShowKey, t.Season
			if show == 0 && !t.Key.Allocated() {
				show, season = core.ShowKey(t.Key.TMDB()), t.Key.Season()
			}
			if s, ok := seasons[airedSeasonID{show, season}]; ok {
				t.ChildCount = s.eligible
				if s.added.Valid {
					t.AddedAt = time.Unix(s.added.Int64, 0).UTC()
				}
				if t.Released.IsZero() && s.date.Valid {
					t.Released = time.Unix(s.date.Int64, 0).UTC()
				}
			}
		}
	}
}

// airedCounts is applyAiredCounts for a slice of catalogue titles.
func (c *Catalog) airedCounts(ctx context.Context, items []core.Title) error {
	ptrs := make([]*core.Title, 0, len(items))
	for i := range items {
		if items[i].Type == core.TypeShow || items[i].Type == core.TypeSeason {
			ptrs = append(ptrs, &items[i])
		}
	}
	if len(ptrs) == 0 {
		return nil
	}
	now, generation := c.snapshotTimeAndGeneration(ctx)
	return applyAiredCounts(ctx, c.db, now, ptrs, c, generation)
}

// listableSeason reports whether a season belongs in listings and navigation:
// its own air date has passed and at least one of its episodes has aired.
// t must carry aired counts (applyAiredCounts).
func listableSeason(t *core.Title, now time.Time) bool {
	return t.IsReleased(now) && (t.ChildCount > 0 || t.ManualType == "season")
}

// SQLite's type-leading indexes can walk every episode in the library to
// tally one show. Disqualify that leading term so the show/season index
// supplies the bounded lookup. PostgreSQL retains its ordinary predicate.
func airedTypeColumn(db *sql.DB) string {
	if store.DialectOf(db) == store.Postgres {
		return "type"
	}
	return "+type"
}
