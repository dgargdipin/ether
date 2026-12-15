package catalog

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func init() {
	// Older rows kept only digital/disc dates. A missing home date on such
	// a row provides no evidence that the movie ever had a cinema release.
	store.RegisterAfter("catalog_theatrical_evidence", "catalog")
	store.Register("catalog_theatrical_evidence", 1, `
ALTER TABLE catalog_home_release ADD COLUMN theatrical INTEGER NOT NULL DEFAULT -1;
CREATE INDEX catalog_home_release_legacy ON catalog_home_release(attempted_at,key) WHERE checked=1 AND theatrical=-1;
`)
}

// homeReleaseAge is the owner-approved cinema-to-home admission window.
const homeReleaseAge = 120 * 24 * time.Hour

// HomeReleaseAgeAdmitted reports admission based on a known cinema date.
func HomeReleaseAgeAdmitted(t *core.Title, now time.Time) bool {
	return t.Type == core.TypeMovie && !t.Released.IsZero() && t.Released.Before(now.Add(-homeReleaseAge))
}

func homeReleaseCutoff(now time.Time) int64 {
	cutoff := now.Add(-homeReleaseAge)
	if cutoff.Nanosecond() != 0 {
		return cutoff.Unix() + 1
	}
	return cutoff.Unix()
}

// HomeReleaseAdmission shifts a known home release date by
// offsetDays (negative admits earlier, positive later).
func HomeReleaseAdmission(earliest time.Time, offsetDays int) time.Time {
	if earliest.IsZero() || offsetDays == 0 {
		return earliest
	}
	return earliest.Add(time.Duration(offsetDays) * 24 * time.Hour)
}

func homeReleaseDeadline(now time.Time, offsetDays int) int64 {
	return now.Add(-time.Duration(offsetDays) * 24 * time.Hour).Unix()
}

// homeReleaseVisible accepts a passed home date. Only when no home date is
// known does the cinema-age admission stand in for one: a known future
// digital date is never overridden.
func homeReleaseVisible(t *core.Title, now time.Time, offsetDays int) bool {
	if t.ManualType != "" {
		return t.IsReleased(now)
	}
	if t.Type != core.TypeMovie {
		return true
	}
	if t.HomeReleaseChecked && !t.HomeReleased.IsZero() {
		return !HomeReleaseAdmission(t.HomeReleased, offsetDays).After(now)
	}
	return HomeReleaseAgeAdmitted(t, now)
}

func (c *Catalog) homeVisible(t *core.Title) bool {
	return homeReleaseVisible(t, c.now(), c.config().HomeReleaseOffsetDays)
}

// homeReleaseSQL's EXISTS sit inside an OR; LIMIT 1 OFFSET 0 keeps each a
// per-row key probe on PostgreSQL, which otherwise hashes it and reads the
// whole of catalog_home_release per request. SQLite probes by key either
// way and needs the LIMIT for the OFFSET.
func homeReleaseSQL(alias string) string {
	return "(" + alias + ".type<>'movie' OR " + alias + ".manual_type<>'' OR (" + alias + ".release_known=1 AND " + alias + ".released_ts<? AND NOT EXISTS (SELECT 1 FROM catalog_home_release hk WHERE hk.key=" + alias + ".key AND hk.checked=1 AND hk.earliest_ts<>0 LIMIT 1 OFFSET 0)) OR EXISTS (SELECT 1 FROM catalog_home_release hr WHERE hr.key=" + alias + ".key AND hr.checked=1 AND hr.earliest_ts<>0 AND hr.earliest_ts<=? LIMIT 1 OFFSET 0))"
}

func (c *Catalog) hydrateHomeRelease(ctx context.Context, items []core.Title) error {
	if len(items) == 0 {
		return nil
	}
	idx := make(map[core.RatingKey][]int, len(items))
	keys := make([]any, 0, len(items))
	for i := range items {
		if _, ok := idx[items[i].Key]; !ok {
			keys = append(keys, int64(items[i].Key))
		}
		idx[items[i].Key] = append(idx[items[i].Key], i)
		items[i].HomeReleaseChecked = false
		items[i].HomeReleased = time.Time{}
		items[i].HomeReleaseFallbackAdmitted = false
	}
	// Bound SQLite parameters independently of the caller's page size. A title
	// can appear in several shelves; hydrate every occurrence from one row.
	const batchSize = 200
	for start := 0; start < len(keys); start += batchSize {
		args := keys[start:min(start+batchSize, len(keys))]
		err := func() error {
			rows, err := c.db.QueryContext(ctx, `SELECT t.key,COALESCE(h.checked,0),COALESCE(h.earliest_ts,0),COALESCE(h.fallback_admitted,0),t.released_ts,t.year FROM catalog_titles t LEFT JOIN catalog_home_release h ON t.key=h.key WHERE t.key IN (`+placeholders(len(args))+`)`, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var key, ts, released int64
				var checked, admitted, year int
				if err := rows.Scan(&key, &checked, &ts, &admitted, &released, &year); err != nil {
					return err
				}
				for _, i := range idx[core.RatingKey(key)] {
					items[i].Released = time.Time{}
					if released != 0 {
						items[i].Released = time.Unix(released, 0).UTC()
					}
					items[i].Year = year
					items[i].HomeReleaseChecked = checked != 0
					items[i].HomeReleaseFallbackAdmitted = admitted != 0
					if ts != 0 {
						items[i].HomeReleased = time.Unix(ts, 0).UTC()
					}
				}
			}
			return rows.Err()
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

func saveHomeReleases(ctx context.Context, tx *sql.Tx, t core.Title, dates *tmdb.ReleaseDates, now int64) error {
	type homeDate struct {
		country string
		kind    int
		ts      int64
	}
	var earliest time.Time
	theatrical := 0
	want := map[homeDate]bool{}
	for _, country := range dates.Results {
		for _, release := range country.ReleaseDate {
			if release.Type >= 1 && release.Type <= 3 {
				theatrical = 1
			}
			if release.Type < 4 || release.Type > 6 {
				continue
			}
			date := tmdb.ParseDate(strings.SplitN(release.ReleaseDate, "T", 2)[0])
			if date.IsZero() {
				continue
			}
			if earliest.IsZero() || date.Before(earliest) {
				earliest = date
			}
			want[homeDate{strings.ToUpper(country.ISO3166), release.Type, date.Unix()}] = true
		}
	}
	// A refresh usually brings the same dates; rewriting them would fire the
	// viewer-policy triggers for nothing.
	same := true
	rows, err := tx.QueryContext(ctx, `SELECT country,kind,released_ts FROM catalog_home_release_dates WHERE key=?`, int64(t.Key))
	if err != nil {
		return err
	}
	n := 0
	for rows.Next() {
		var d homeDate
		if err := rows.Scan(&d.country, &d.kind, &d.ts); err != nil {
			rows.Close()
			return err
		}
		same = same && want[d]
		n++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if !same || n != len(want) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_home_release_dates WHERE key=?`, int64(t.Key)); err != nil {
			return err
		}
		var args []any
		for d := range want {
			args = append(args, int64(t.Key), d.country, d.kind, d.ts)
		}
		for start := 0; start < len(args); start += 800 {
			part := args[start:min(start+800, len(args))]
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES `+valueRows(len(part)/4, 4)+` ON CONFLICT DO NOTHING`, part...); err != nil {
				return err
			}
		}
	}
	var ts int64
	if !earliest.IsZero() {
		ts = earliest.Unix()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO catalog_home_release(key,checked,earliest_ts,attempted_at,theatrical) VALUES(?,1,?,?,?) ON CONFLICT(key) DO UPDATE SET checked=1,earliest_ts=excluded.earliest_ts,attempted_at=excluded.attempted_at,theatrical=excluded.theatrical`, int64(t.Key), ts, now, theatrical)
	return err
}

// TheatricalOnlyMovies requires positive cinema evidence and no dated home release.
func (c *Catalog) TheatricalOnlyMovies(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]bool {
	out := map[core.RatingKey]bool{}
	for batch := range store.Chunks(keys, 500) {
		args := make([]any, 0, len(batch))
		for _, key := range batch {
			args = append(args, key)
		}
		rows, err := c.db.QueryContext(ctx, `SELECT key FROM catalog_home_release
 WHERE checked=1 AND theatrical=1 AND earliest_ts=0 AND key IN (`+placeholders(len(args))+`)`, args...)
		if err != nil {
			return out
		}
		for rows.Next() {
			var key core.RatingKey
			if err := rows.Scan(&key); err == nil {
				out[key] = true
			}
		}
		rows.Close()
	}
	return out
}

func (c *Catalog) HomeReleases(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]time.Time, error) {
	out := map[core.RatingKey]time.Time{}
	for start := 0; start < len(keys); start += 500 {
		batch := keys[start:min(start+500, len(keys))]
		args := make([]any, len(batch))
		for i, k := range batch {
			args[i] = int64(k)
		}
		rows, err := c.db.QueryContext(ctx, `SELECT key,earliest_ts FROM catalog_home_release WHERE checked=1 AND key IN (`+placeholders(len(batch))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key, ts int64
			if err = rows.Scan(&key, &ts); err != nil {
				rows.Close()
				return nil, err
			}
			if ts != 0 {
				out[core.RatingKey(key)] = time.Unix(ts, 0).UTC()
			} else {
				out[core.RatingKey(key)] = time.Time{}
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

// A recent exact search hit may have only TMDB's cinema date. Check one
// such movie before applying the digital release gate, using the same
// detail refresh as an item open and only on searches that can wait.
func (c *Catalog) checkExactSearchMovieHomeRelease(ctx context.Context, q searchQuery, items []core.Title) {
	if c.config().ReleaseMode != config.ModeDigital || !core.ExplicitSearch(ctx) || noReadWait(ctx) || !c.TMDBConfigured() || q.join == "" {
		return
	}
	for i := range items {
		t := &items[i]
		if t.Key.Kind() != core.KindMovie || t.Key.Allocated() || t.ManualType != "" || c.homeVisible(t) ||
			strings.Join(searchWords(t.Title), "") != q.join {
			continue
		}
		if err := c.hydrateHomeRelease(ctx, items[i:i+1]); err != nil || t.HomeReleaseChecked || c.homeVisible(t) {
			return
		}
		id := t.Key.TMDB()
		key := movieRefreshKey(id)
		if !c.refreshMissed(key) && c.hydrate(ctx, key, searchRemoteWait, func(ctx context.Context) error {
			return c.fetchMovieDetails(ctx, id)
		}) == nil {
			if st, err := c.loadByKey(ctx, t.Key); err == nil {
				score := t.SearchScore
				*t = st.t
				t.SearchScore = score
			}
		}
		return
	}
}

// BackfillHomeReleases fetches at most limit details, never from a browse.
// Missing and future dates are revisited daily; failures also cool down for a
// day so an unavailable title cannot starve the remaining catalogue.
// Recently reached dates are rechecked daily; settled dates are revisited
// after 90 days to pick up later corrections.
func (c *Catalog) BackfillHomeReleases(ctx context.Context, limit int) (int, error) {
	return c.backfillHomeReleases(ctx, limit, false)
}

func (c *Catalog) backfillHomeReleases(ctx context.Context, limit int, legacyOnly bool) (int, error) {
	if !c.TMDBConfigured() || limit <= 0 || !c.demanded(false) {
		return 0, nil
	}
	now := c.now().Unix()
	dayAgo := now - int64((24 * time.Hour).Seconds())
	query := `SELECT t.key,t.tmdb_id FROM catalog_titles t LEFT JOIN catalog_home_release h ON h.key=t.key
 WHERE t.type='movie' AND t.tmdb_id>0 AND t.adult=0 AND t.release_known=1 AND t.released_ts<=?
 AND (h.key IS NULL OR (h.attempted_at<=? AND (h.checked=0 OR h.earliest_ts=0 OR h.earliest_ts>? OR h.attempted_at<=?)))
 ORDER BY COALESCE(h.attempted_at,0), t.browsable DESC, t.popularity DESC,t.key LIMIT ?`
	args := []any{now, dayAgo, now - int64((30 * 24 * time.Hour).Seconds()), now - int64((90 * 24 * time.Hour).Seconds()), limit}
	if legacyOnly {
		query = `SELECT t.key,t.tmdb_id FROM catalog_home_release h JOIN catalog_titles t ON t.key=h.key
 WHERE h.checked=1 AND h.theatrical=-1 AND h.attempted_at<=? AND t.type='movie' AND t.tmdb_id>0
 AND t.adult=0 ORDER BY h.attempted_at,h.key LIMIT ?`
		args = []any{dayAgo, limit}
	}
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	type movie struct {
		key, id int64
	}
	var movies []movie
	for rows.Next() {
		var m movie
		if err = rows.Scan(&m.key, &m.id); err != nil {
			rows.Close()
			return 0, err
		}
		movies = append(movies, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	count := 0
	for _, m := range movies {
		if err = ctx.Err(); err != nil {
			return count, err
		}
		_, err = c.db.ExecContext(ctx, `INSERT INTO catalog_home_release(key,attempted_at) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET attempted_at=excluded.attempted_at`, m.key, now)
		if err != nil {
			return count, err
		}
		d, fetchErr := c.tmdb().MovieDetails(ctx, m.id)
		if fetchErr != nil || d == nil || (legacyOnly && d.ReleaseDates == nil) {
			continue
		}
		t := c.movieDetailsToTitle(ctx, d)
		if err = c.upsert(ctx, t, upsertOpts{browsable: c.meetsThreshold(t), detail: true, releaseDates: d.ReleaseDates}); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}
