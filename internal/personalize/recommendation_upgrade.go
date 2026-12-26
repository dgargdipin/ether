package personalize

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	recommendationHistoryUpgrade  = "recommendation-history-v1"
	recommendationHistoryBatch    = 128
	recommendationEvidenceUpgrade = "recommendation-evidence-v1"
)

func init() {
	store.Register("personalize", 8, `
CREATE TABLE personalize_recommendation_upgrades (name TEXT PRIMARY KEY);
`)
	// The history upgrade walks these keys in day/time order. The original
	// day-only and viewer-first indexes can re-sort an entire day per page.
	store.Register("personalize", 10, `
CREATE INDEX personalize_row_impr_history ON personalize_row_impressions(day,user_id,hub_id);
CREATE INDEX personalize_item_impr_history ON personalize_item_impressions(day,user_id,item_key,hub_id);
CREATE INDEX personalize_plays_history ON personalize_plays(started_at,id);
`)
	store.RegisterLocalTable("personalize_recommendation_upgrades")
}

type recommendationHistoryCursor struct {
	Stage       int
	From, Until int   // local calendar days, inclusive
	End         int64 // last eligible play timestamp
	Day         int
	User, Item  int64
	Hub         string
	At, ID      int64
}

// UpgradeRecommendationHistory runs before the engine starts recording. The
// transferable checkpoint is committed with each batch so additive counters
// survive interruption and a logical restore without being applied twice. The
// local completion marker is recreated on restore, after checking the checkpoint.
func (o Options) UpgradeRecommendationHistory(ctx context.Context) error {
	o.defaults()
	s := &sqlStore{db: o.DB, loc: o.Location}
	unlock, err := store.SessionLock(ctx, s.db, recommendationHistoryUpgrade)
	if err != nil {
		return err
	}
	if unlock != nil {
		defer unlock()
	}
	var value string
	err = s.db.QueryRowContext(ctx, `SELECT name FROM personalize_recommendation_upgrades WHERE name=?`, recommendationHistoryUpgrade).Scan(&value)
	if err == nil {
		return s.restoreRecentRecommendationEvidence(ctx, o.Now())
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var cursor recommendationHistoryCursor
	err = s.db.QueryRowContext(ctx, `SELECT v FROM personalize_meta WHERE k=?`, recommendationHistoryUpgrade).Scan(&value)
	switch {
	case err == nil:
		if err := json.Unmarshal([]byte(value), &cursor); err != nil {
			return err
		}
	case errors.Is(err, sql.ErrNoRows):
		now := o.Now().In(s.loc)
		cursor.From = max(shiftCalendarDay(dayOf(now, s.loc), -89), dayOf(now.Add(-o.Retention), s.loc))
		cursor.Until, cursor.End = dayOf(now, s.loc), ms(now)
		// An already recording installation has authoritative counters from
		// its earliest recorded day onward, including on an imported image.
		var first sql.NullInt64
		if err := s.db.QueryRowContext(ctx, `SELECT MIN(day) FROM (
			SELECT MIN(day) AS day FROM personalize_recommendation_days
			UNION ALL SELECT MIN(day) FROM personalize_recommendation_starts
		) AS recorded`).Scan(&first); err != nil {
			return err
		}
		if first.Valid && int(first.Int64) <= cursor.Until {
			firstDay := int(first.Int64)
			cursor.Until, cursor.End = shiftCalendarDay(firstDay, -1), ms(calendarDayStart(firstDay, s.loc))-1
		}
	default:
		return err
	}

	stages := []func(context.Context, *sql.Tx, *recommendationHistoryCursor) (int, error){
		backfillRecommendationRows, backfillRecommendationTitles, s.backfillRecommendationPlays,
	}
	if cursor.Stage < len(stages) {
		store.WorkProgress(ctx, "personalize/8", cursor.Stage, len(stages))
	}
	for cursor.Stage < len(stages) {
		stage := cursor.Stage
		if err := recommendationHistoryTransaction(ctx, s.db, func(tx *sql.Tx) error {
			count, err := stages[cursor.Stage](ctx, tx, &cursor)
			if err != nil {
				return fmt.Errorf("recommendation history stage %d: %w", cursor.Stage, err)
			}
			if count < recommendationHistoryBatch {
				cursor.Stage++
				cursor.Day, cursor.User, cursor.Item, cursor.Hub = 0, 0, 0, ""
			}
			checkpoint, err := json.Marshal(cursor)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO personalize_meta(k, v) VALUES (?, ?)
				ON CONFLICT(k) DO UPDATE SET v=excluded.v`, recommendationHistoryUpgrade, string(checkpoint))
			return err
		}); err != nil {
			return err
		}
		if cursor.Stage != stage {
			store.WorkProgress(ctx, "personalize/8", cursor.Stage, len(stages))
		}
	}
	if err := s.restoreRecentRecommendationEvidence(ctx, o.Now()); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO personalize_recommendation_upgrades(name) VALUES (?)
  ON CONFLICT(name) DO NOTHING`, recommendationHistoryUpgrade)
	return err
}

// Pre-upgrade rows retained only their first and last item observation;
// those are the only timestamps we can restore. Historical devices with
// no identifiable app stay in the report's unknown bucket.
func (s *sqlStore) restoreRecentRecommendationEvidence(ctx context.Context, now time.Time) error {
	// Done once: every later start only reads the marker.
	var done string
	err := s.db.QueryRowContext(ctx, `SELECT name FROM personalize_recommendation_upgrades WHERE name=?`, recommendationEvidenceUpgrade).Scan(&done)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return recommendationHistoryTransaction(ctx, s.db, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO personalize_recommendation_upgrades(name) VALUES (?)
			ON CONFLICT(name) DO NOTHING`, recommendationEvidenceUpgrade)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
		cutoff := now.Add(-attributionWindow)
		for _, timestamp := range []string{"i.first_at", "i.last_at"} {
			_, err := tx.ExecContext(ctx, `INSERT INTO personalize_recommendation_observations
				(user_id,item_key,observed_at,day,hub_id,app,session_id,kind,rank)
				SELECT i.user_id,i.item_key,`+timestamp+`,i.day,i.hub_id,d.app,'',i.kind,i.best_rank
				FROM personalize_item_impressions i
				JOIN personalize_row_impressions r USING (day,user_id,hub_id)
				JOIN personalize_recommendation_days d ON d.day=i.day AND d.user_id=i.user_id AND d.hub_id=i.hub_id
				 AND d.app=LOWER(TRIM(r.device)) AND d.kind=r.kind
				WHERE i.day BETWEEN ? AND ? AND `+timestamp+` BETWEEN ? AND ? AND d.first_at=0
				 AND d.app IN ('plex','jellyfin','emby','vela','silo','stremio','xtream')
				 AND NOT EXISTS (SELECT 1 FROM personalize_recommendation_entries e
				  WHERE e.user_id=i.user_id AND e.item_key=i.item_key AND e.day=i.day AND e.hub_id=i.hub_id)
				ON CONFLICT(user_id,item_key,observed_at,hub_id,app,session_id) DO NOTHING`,
				dayOf(cutoff, s.loc), dayOf(now, s.loc), ms(cutoff), ms(now))
			if err != nil {
				return err
			}
		}
		// Keep live title deduplication consistent with the impressions
		// already counted by the history upgrade.
		_, err = tx.ExecContext(ctx, `INSERT INTO personalize_recommendation_entries
   (user_id,item_key,day,hub_id,app,last_at,rank)
   SELECT o.user_id,o.item_key,o.day,o.hub_id,o.app,MAX(o.observed_at),MIN(o.rank)
   FROM personalize_recommendation_observations o
   JOIN personalize_recommendation_days d USING (day,user_id,hub_id,app)
   WHERE o.observed_at BETWEEN ? AND ? AND d.first_at=0
   GROUP BY o.user_id,o.item_key,o.day,o.hub_id,o.app
   ON CONFLICT(user_id,item_key,day,hub_id,app) DO NOTHING`, ms(cutoff), ms(now))
		return err
	})
}

func recommendationHistoryTransaction(ctx context.Context, db *sql.DB, apply func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := apply(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func recommendationHistoryPage[T any](ctx context.Context, tx *sql.Tx, query string, args []any, scan func(*sql.Rows, *T) error) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query, append(args, recommendationHistoryBatch)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := make([]T, 0, recommendationHistoryBatch)
	for rows.Next() {
		var item T
		if err := scan(rows, &item); err != nil {
			return nil, err
		}
		page = append(page, item)
	}
	return page, rows.Err()
}

func (c *recommendationHistoryCursor) impressionStart() (int, int64) {
	if c.Day < c.From {
		// Start before every valid viewer on the first eligible day.
		return c.From, math.MinInt64
	}
	return c.Day, c.User
}

const recommendationTitleHistorySQL = `SELECT i.day, i.user_id, i.item_key, i.hub_id, COALESCE(r.kind,'')
		FROM personalize_item_impressions i LEFT JOIN personalize_row_impressions r
		ON r.user_id=i.user_id AND r.day=i.day AND r.hub_id=i.hub_id
		WHERE i.day <= ? AND (i.day,i.user_id,i.item_key,i.hub_id)>(?,?,?,?)
		ORDER BY i.day,i.user_id,i.item_key,i.hub_id LIMIT ?`

func backfillRecommendationRows(ctx context.Context, tx *sql.Tx, c *recommendationHistoryCursor) (int, error) {
	type row struct {
		day, position            int
		user                     int64
		hub, kind, title, device string
	}
	day, user := c.impressionStart()
	page, err := recommendationHistoryPage(ctx, tx, `SELECT day, user_id, hub_id, kind, title, device, best_position
		FROM personalize_row_impressions WHERE day <= ? AND (day,user_id,hub_id)>(?,?,?)
		ORDER BY day,user_id,hub_id LIMIT ?`, []any{c.Until, day, user, c.Hub}, func(r *sql.Rows, v *row) error {
		return r.Scan(&v.day, &v.user, &v.hub, &v.kind, &v.title, &v.device, &v.position)
	})
	if err != nil {
		return 0, err
	}
	args := make([]any, 0, len(page)*7)
	for _, r := range page {
		c.Day, c.User, c.Hub = r.day, r.user, r.hub
		if r.user <= 0 || !recommendationKind(r.kind) {
			continue
		}
		position := 0
		if strings.HasPrefix(r.hub, "home.") && r.position >= 0 {
			position = r.position + 1
		}
		args = append(args, r.day, r.kind, r.user, r.hub, historicalRecommendationApp(r.device), r.title, position)
	}
	if len(args) > 0 {
		_, err := tx.ExecContext(ctx, `INSERT INTO personalize_recommendation_days
			(day, kind, user_id, hub_id, app, title, position) VALUES `+recommendationValues(len(args)/7, 7)+
			` ON CONFLICT(day, user_id, hub_id, app) DO NOTHING`, args...)
		if err != nil {
			return 0, err
		}
	}
	return len(page), nil
}

func backfillRecommendationTitles(ctx context.Context, tx *sql.Tx, c *recommendationHistoryCursor) (int, error) {
	type item struct {
		day       int
		user, key int64
		hub, kind string
	}
	day, user := c.impressionStart()
	page, err := recommendationHistoryPage(ctx, tx, recommendationTitleHistorySQL, []any{c.Until, day, user, c.Item, c.Hub},
		func(r *sql.Rows, v *item) error { return r.Scan(&v.day, &v.user, &v.key, &v.hub, &v.kind) })
	if err != nil {
		return 0, err
	}
	titles := make(map[recommendationTitleDay]int)
	for _, item := range page {
		c.Day, c.User, c.Item, c.Hub = item.day, item.user, item.key, item.hub
		if item.user > 0 && item.key != 0 && recommendationKind(item.kind) {
			titles[recommendationTitleDay{item.kind, item.day, item.user, core.RatingKey(item.key)}]++
		}
	}
	if len(titles) > 0 {
		args := make([]any, 0, len(titles)*6)
		for title, count := range titles {
			args = append(args, title.kind, title.day, title.user, int64(title.key), count, 0)
		}
		if err := addHistoricalTitles(ctx, tx, args...); err != nil {
			return 0, err
		}
	}
	return len(page), nil
}

func (s *sqlStore) backfillRecommendationPlays(ctx context.Context, tx *sql.Tx, c *recommendationHistoryCursor) (int, error) {
	at, id := c.At, c.ID
	if from := ms(calendarDayStart(c.From, s.loc)); at < from {
		at, id = from-1, math.MaxInt64
	}
	page, err := recommendationHistoryPage(ctx, tx, `SELECT id,user_id,item_key,hub_id,kind,started_at,duration_ms,start_fraction,max_fraction,completed
		FROM personalize_plays WHERE started_at <= ? AND (started_at,id)>(?,?)
		ORDER BY started_at,id LIMIT ?`, []any{c.End, at, id}, func(r *sql.Rows, p *playRecord) error {
		var at, duration int64
		var completed int
		err := r.Scan(&p.id, &p.userID, &p.key, &p.hubID, &p.kind, &at, &duration, &p.startFraction, &p.maxFraction, &completed)
		p.started, p.duration, p.completed = fromMS(at), time.Duration(duration)*time.Millisecond, completed != 0
		return err
	})
	if err != nil {
		return 0, err
	}
	for _, p := range page {
		c.At, c.ID = ms(p.started), p.id
		if p.userID <= 0 {
			continue
		}
		attributed, err := s.convertHistoricalRecommendation(ctx, tx, c.From, p)
		if err != nil {
			return 0, err
		}
		if err := s.countRecommendationStart(ctx, tx, p.started, p.userID, attributed); err != nil {
			return 0, err
		}
	}
	return len(page), nil
}

// Pre-upgrade impressions have no per-app item log. The reconstructed
// cohort carries the historical device classification, including "unknown".
const historicalRecommendationEvidence = `SELECT i.day, i.hub_id, d.app, i.item_key, d.kind,
 CASE WHEN i.last_at <= ? THEN i.last_at ELSE i.first_at END AS observed_at,
 i.best_rank AS rank, '' AS session_id
 FROM personalize_item_impressions i
 JOIN personalize_recommendation_days d USING (day,user_id,hub_id)
 WHERE i.user_id=? AND i.item_key IN (%s) AND i.hub_id=? AND d.kind=?
 AND i.day BETWEEN ? AND ? AND i.last_at>=? AND i.first_at<=?
 AND (i.last_at<=? OR i.first_at>=?)`

func (s *sqlStore) convertHistoricalRecommendation(ctx context.Context, tx *sql.Tx, fromDay int, p playRecord) (bool, error) {
	if p.hubID == "" || !recommendationKind(p.kind) {
		return false, nil
	}
	match, err := s.matchRecommendation(ctx, tx, p, attributionKeys(p.key), "", fromDay, true)
	if err != nil || match.hub == "" {
		return false, err
	}
	// The title page has already been rebuilt. Credit only an existing
	// counter so missing or unsupported evidence cannot invent a title.
	result, err := tx.ExecContext(ctx, `UPDATE personalize_recommendation_titles SET plays=plays+1
  WHERE kind=? AND day=? AND user_id=? AND item_key=? AND impressions>0`, match.cohortKind, match.day, match.user, match.item)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE personalize_recommendation_days SET play_id=?, completed=?, watched_ms=?
  WHERE day=? AND user_id=? AND hub_id=? AND app=? AND play_id=0`,
		p.id, store.BoolInt(p.completed), p.watched().Milliseconds(), match.day, match.user, match.hub, match.app)
	return err == nil, err
}

func addHistoricalTitles(ctx context.Context, tx *sql.Tx, args ...any) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO personalize_recommendation_titles(kind,day,user_id,item_key,impressions,plays)
		VALUES `+recommendationValues(len(args)/6, 6)+` ON CONFLICT(kind,day,user_id,item_key) DO UPDATE SET
		impressions=personalize_recommendation_titles.impressions+excluded.impressions,
		plays=personalize_recommendation_titles.plays+excluded.plays`, args...)
	return err
}

func historicalRecommendationApp(device string) string {
	app := recommendationApp(core.Protocol(strings.ToLower(strings.TrimSpace(device))))
	if app == "other" {
		return "unknown"
	}
	return app
}
