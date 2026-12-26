package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// One durable global chart per window and media type, shared by every viewer.
// Never substitute popularity or a production-country filter for audience trends.
const trendPoolSize = 200
const trendRefresh = time.Hour
const trendRetry = 5 * time.Minute
const trendMaxAge = 7 * 24 * time.Hour

func init() {
	store.Register("catalog", 8, `CREATE TABLE catalog_trends (
 name TEXT NOT NULL, media_type TEXT NOT NULL, items TEXT NOT NULL DEFAULT '[]',
 fetched_at INTEGER NOT NULL DEFAULT 0, attempted_at INTEGER NOT NULL DEFAULT 0,
 failed INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(name,media_type));`)
}

type TrendStatus struct {
	Source      string         `json:"source"`
	Scope       string         `json:"scope"`
	Window      string         `json:"window"`
	MediaType   core.MediaType `json:"mediaType"`
	Titles      int            `json:"titles"`
	FetchedAt   *time.Time     `json:"fetchedAt,omitempty"`
	AttemptedAt *time.Time     `json:"attemptedAt,omitempty"`
	State       string         `json:"state"`
}

type trendSnapshot struct {
	items              []core.Title
	fetched, attempted time.Time
	failed             bool
}

func (c *Catalog) loadTrend(ctx context.Context, name string, typ core.MediaType) trendSnapshot {
	s, err := c.readTrend(ctx, name, typ)
	if err != nil {
		return trendSnapshot{}
	}
	return s
}

func (c *Catalog) readTrend(ctx context.Context, name string, typ core.MediaType) (trendSnapshot, error) {
	var raw string
	var fetched, attempted int64
	var failed int
	err := c.db.QueryRowContext(ctx, `SELECT items,fetched_at,attempted_at,failed FROM catalog_trends WHERE name=? AND media_type=?`, name, string(typ)).Scan(&raw, &fetched, &attempted, &failed)
	if errors.Is(err, sql.ErrNoRows) {
		return trendSnapshot{}, nil
	}
	if err != nil {
		return trendSnapshot{}, err
	}
	s := trendSnapshot{failed: failed != 0}
	if fetched > 0 {
		s.fetched = time.Unix(fetched, 0)
	}
	if attempted > 0 {
		s.attempted = time.Unix(attempted, 0)
	}
	err = json.Unmarshal([]byte(raw), &s.items)
	return s, err
}

func (c *Catalog) trendDue(s trendSnapshot) bool {
	if s.failed {
		return schedule.Due(c.now(), s.attempted, trendRetry)
	}
	return s.fetched.IsZero() || schedule.Due(c.now(), s.fetched, trendRefresh)
}
func (c *Catalog) refreshTrend(ctx context.Context, name string, typ core.MediaType) (trendSnapshot, error) {
	return c.trendFlights.Do(ctx, name+string(typ), func(ctx context.Context) (trendSnapshot, error) {
		old := c.loadTrend(ctx, name, typ)
		if !c.trendDue(old) {
			return old, nil
		}
		if !c.TMDBConfigured() {
			return trendSnapshot{}, nil
		}
		fetch, cancel := withProviderBudget(ctx, 90*time.Second)
		defer cancel()
		items, err := c.fetchList(fetch, name, typ, trendPoolSize)
		if errors.Is(err, tmdb.ErrNoKey) {
			return trendSnapshot{}, nil
		}
		if err == nil && len(items) == 0 {
			err = errors.New("empty trending response")
		}
		ctx, release := withoutProviderBudget(ctx)
		defer release()
		if err == nil {
			err = c.upsertSummaries(context.WithValue(ctx, chartWriteKey{}, true), items, false)
		}
		if err != nil {
			// Keep the entire last successful chart, not a partial page or an empty outage.
			if ctx.Err() == nil {
				_, _ = c.db.ExecContext(ctx, `INSERT INTO catalog_trends(name,media_type,attempted_at,failed) VALUES(?,?,?,1) ON CONFLICT(name,media_type) DO UPDATE SET attempted_at=excluded.attempted_at,failed=1`, name, string(typ), c.now().Unix())
				c.writeGen.Add(1)
			}
			return old, err
		}
		raw, err := json.Marshal(items)
		if err != nil {
			return old, err
		}
		at := c.now()
		_, err = c.db.ExecContext(ctx, `INSERT INTO catalog_trends(name,media_type,items,fetched_at,attempted_at,failed) VALUES(?,?,?,?,?,0) ON CONFLICT(name,media_type) DO UPDATE SET items=excluded.items,fetched_at=excluded.fetched_at,attempted_at=excluded.attempted_at,failed=0`, name, string(typ), string(raw), at.Unix(), at.Unix())
		if err != nil {
			return old, err
		}
		c.writeGen.Add(1)
		return trendSnapshot{items: items, fetched: at, attempted: at}, nil
	})
}
func (c *Catalog) readTrendingList(ctx context.Context, name string, typ core.MediaType, limit int, build bool) ([]core.Title, error) {
	if typ == "" {
		a, ea := c.readTrendingList(ctx, name, core.TypeMovie, limit, build)
		b, eb := c.readTrendingList(ctx, name, core.TypeShow, limit, build)
		out := make([]core.Title, 0, len(a)+len(b))
		for i := 0; i < len(a) || i < len(b); i++ {
			if i < len(a) {
				out = append(out, a[i])
			}
			if i < len(b) {
				out = append(out, b[i])
			}
		}
		if len(out) == 0 {
			return nil, errors.Join(ea, eb)
		}
		return limitTitles(out, limit), nil
	}
	s := c.loadTrend(ctx, name, typ)
	var err error
	refreshKey := "chart:" + name + ":" + string(typ)
	if s.fetched.IsZero() || c.now().Sub(s.fetched) > trendMaxAge {
		if build || noReadWait(ctx) {
			if !c.refreshMissed(refreshKey) {
				bgCtx := core.WithoutLocalResponse(WithReadWaitBudget(ctx, hydrateBudget))
				var wait time.Duration
				if build {
					wait = hydrateBudget
				}
				value, refreshErr := c.hydrateValue(bgCtx, refreshKey, wait, func(ctx context.Context) (any, error) {
					return c.refreshTrend(ctx, name, typ)
				})
				if build && refreshErr == nil {
					s = value.(trendSnapshot)
				} else if build {
					return nil, refreshErr
				}
			}
			if build && (s.fetched.IsZero() || c.now().Sub(s.fetched) > trendMaxAge) {
				return nil, errHydrating
			}
		} else {
			s, err = c.refreshTrend(ctx, name, typ)
		}
	} else if c.trendDue(s) {
		bgCtx := core.WithoutLocalResponse(WithReadWaitBudget(ctx, hydrateBudget))
		_, _ = c.hydrateValue(bgCtx, refreshKey, 0, func(ctx context.Context) (any, error) {
			return c.refreshTrend(ctx, name, typ)
		})
	}
	if err != nil && (s.fetched.IsZero() || c.now().Sub(s.fetched) > trendMaxAge) {
		return nil, err
	}
	return c.trendTitles(ctx, s, limit)
}

// CachedTrend returns the full stored chart without refreshing it. Callers
// can apply library membership before taking their own slice of the chart.
func (c *Catalog) CachedTrend(ctx context.Context, name string, typ core.MediaType) ([]core.Title, error) {
	if !c.TMDBConfigured() {
		return nil, nil
	}
	return c.trendTitles(ctx, c.loadTrend(ctx, name, typ), trendPoolSize)
}

func (c *Catalog) trendTitles(ctx context.Context, s trendSnapshot, limit int) ([]core.Title, error) {
	if s.fetched.IsZero() || c.now().Sub(s.fetched) > trendMaxAge {
		return nil, nil
	}
	// Availability and viewer policy are applied by the ordinary callers, never bypassed.
	keys := make([]core.RatingKey, 0, len(s.items))
	for _, t := range s.items {
		keys = append(keys, t.Key)
	}
	hydrated, loadErr := c.titlesByKeys(ctx, keys)
	if loadErr != nil {
		return nil, loadErr
	}
	byKey := map[core.RatingKey]core.Title{}
	for _, t := range hydrated {
		byKey[t.Key] = t
	}
	ordered := make([]core.Title, 0, len(s.items))
	for _, t := range s.items {
		if full, ok := byKey[t.Key]; ok {
			ordered = append(ordered, full)
		}
	}
	return limitTitles(c.releasedTitles(ctx, ordered), limit), nil
}

func (c *Catalog) TrendStatus(ctx context.Context) []TrendStatus {
	out := []TrendStatus{}
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		for _, window := range []string{"day", "week"} {
			s := c.loadTrend(ctx, "trending_"+window, typ)
			st := TrendStatus{Source: "TMDB", Scope: "Global", Window: window, MediaType: typ, Titles: len(s.items), State: "waiting"}
			if !s.fetched.IsZero() {
				st.FetchedAt = &s.fetched
				st.State = "fresh"
				if c.trendDue(s) || s.failed {
					st.State = "stale"
				}
				if c.now().Sub(s.fetched) > trendMaxAge {
					st.State = "expired"
				}
			}
			if !s.attempted.IsZero() {
				st.AttemptedAt = &s.attempted
			}
			if !c.TMDBConfigured() {
				st.State = "unconfigured"
			}
			out = append(out, st)
		}
	}
	return out
}
