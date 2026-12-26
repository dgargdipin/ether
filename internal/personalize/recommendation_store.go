package personalize

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("personalize", 7, `
CREATE TABLE personalize_recommendation_days (
  day INTEGER NOT NULL,
  kind TEXT NOT NULL,
  user_id INTEGER NOT NULL,
  hub_id TEXT NOT NULL,
  app TEXT NOT NULL,
  title TEXT NOT NULL,
  position INTEGER NOT NULL,
  play_id INTEGER NOT NULL DEFAULT 0,
  completed INTEGER NOT NULL DEFAULT 0,
  watched_ms INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, user_id, hub_id, app)
);
CREATE INDEX personalize_rec_days_kind ON personalize_recommendation_days(kind, day);
CREATE INDEX personalize_rec_days_viewer ON personalize_recommendation_days(user_id, day);
CREATE TABLE personalize_recommendation_entries (
  user_id INTEGER NOT NULL,
  item_key INTEGER NOT NULL,
  day INTEGER NOT NULL,
  hub_id TEXT NOT NULL,
  app TEXT NOT NULL,
  last_at INTEGER NOT NULL,
  rank INTEGER NOT NULL,
  PRIMARY KEY (user_id, item_key, day, hub_id, app)
);
CREATE INDEX personalize_rec_entries_day ON personalize_recommendation_entries(day);
CREATE TABLE personalize_recommendation_titles (
  kind TEXT NOT NULL,
  day INTEGER NOT NULL,
  user_id INTEGER NOT NULL,
  item_key INTEGER NOT NULL,
  impressions INTEGER NOT NULL DEFAULT 0,
  plays INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (kind, day, user_id, item_key)
);
CREATE INDEX personalize_rec_titles_day ON personalize_recommendation_titles(day);
CREATE INDEX personalize_rec_titles_viewer ON personalize_recommendation_titles(user_id, kind, day);
CREATE TABLE personalize_recommendation_starts (
  day INTEGER NOT NULL,
  user_id INTEGER NOT NULL,
  starts INTEGER NOT NULL,
  attributed INTEGER NOT NULL,
  PRIMARY KEY (day, user_id)
);
CREATE INDEX personalize_rec_starts_viewer ON personalize_recommendation_starts(user_id, day);
CREATE TABLE personalize_recommendation_deliveries (
  id TEXT PRIMARY KEY,
  day INTEGER NOT NULL,
  user_id INTEGER NOT NULL
);
CREATE INDEX personalize_rec_deliveries_day ON personalize_recommendation_deliveries(day);
CREATE INDEX personalize_rec_deliveries_viewer ON personalize_recommendation_deliveries(user_id);
`)
	store.Register("personalize", 16, `
ALTER TABLE personalize_recommendation_days ADD COLUMN first_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE personalize_serves ADD COLUMN app TEXT NOT NULL DEFAULT '';
ALTER TABLE personalize_serves ADD COLUMN session_id TEXT NOT NULL DEFAULT '';
CREATE TABLE personalize_recommendation_observations (
  user_id INTEGER NOT NULL,
  item_key INTEGER NOT NULL,
  observed_at INTEGER NOT NULL,
  day INTEGER NOT NULL,
  hub_id TEXT NOT NULL,
  app TEXT NOT NULL,
  session_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  rank INTEGER NOT NULL,
  PRIMARY KEY (user_id, item_key, observed_at, hub_id, app, session_id)
);
CREATE INDEX personalize_rec_observation_time ON personalize_recommendation_observations(observed_at);
`)

}

func recommendationApp(surface core.Protocol) string {
	switch surface {
	case "plex", "jellyfin", "emby", "vela", "silo", "stremio", "xtream":
		return string(surface)
	default:
		return "other"
	}
}

func recommendationKind(kind string) bool {
	switch kind {
	case "", KindContinue, KindUpNext, KindPlaylists, KindFavorites:
		return false
	default:
		return true
	}
}

type recommendationCohort struct {
	day      int
	user     int64
	hub, app string
}

type recommendationExposure struct {
	kind, title string
	at          int64
	position    int
}

type recommendationEntry struct {
	recommendationCohort
	key core.RatingKey
}

type recommendationTitleDay struct {
	kind string
	day  int
	user int64
	key  core.RatingKey
}

// One exposure per viewer, concrete row, app and local day. The first
// observed position is kept so refreshing Home cannot shift its denominator.
// Entries deduplicate the title counters without reading the raw impression log.
func (s *sqlStore) writeRecommendationImpressions(ctx context.Context, tx *sql.Tx, batch []impression) error {
	cohorts := map[recommendationCohort]recommendationExposure{}
	type observation struct {
		at   int64
		rank int
	}
	entries := map[recommendationEntry]observation{}
	type observedItem struct {
		recommendationEntry
		at      int64
		session string
	}
	type placement struct {
		kind string
		rank int
	}
	evidence := map[observedItem]placement{}
	for _, imp := range batch {
		observed := imp.observationTime()
		day, at := dayOf(observed, s.loc), ms(observed)
		for _, row := range imp.rows {
			if imp.userID <= 0 || len(row.keys) == 0 {
				continue
			}
			cohort := recommendationCohort{day, imp.userID, row.hubID, imp.app}
			if !row.skipAnalytics && recommendationKind(row.kind) {
				pos := 0
				if imp.home {
					pos = row.position + 1
				}
				candidate := recommendationExposure{row.kind, row.title, at, pos}
				if old, exists := cohorts[cohort]; !exists || earlierRecommendationExposure(candidate, old) {
					cohorts[cohort] = candidate
				}
			}
			for index, key := range row.keys {
				if key != 0 {
					entry := recommendationEntry{cohort, key}
					rank := row.position*1000 + row.itemOffset + index
					obs := observedItem{entry, at, imp.hc.SessionID}
					if old, exists := evidence[obs]; !exists || rank < old.rank || (rank == old.rank && row.kind < old.kind) {
						evidence[obs] = placement{row.kind, rank}
					}
					if old, exists := entries[entry]; !exists || at > old.at || (at == old.at && rank < old.rank) {
						entries[entry] = observation{at, rank}
					}
				}
			}
		}
	}
	cohortKeys := slices.SortedFunc(maps.Keys(cohorts), compareRecommendationCohort)
	canonical := make(map[recommendationCohort]string, len(cohortKeys))
	for chunk := range slices.Chunk(cohortKeys, 100) {
		args := make([]any, 0, len(chunk)*8)
		for _, key := range chunk {
			row := cohorts[key]
			args = append(args, key.day, row.kind, key.user, key.hub, key.app, row.title, row.position, row.at)
		}
		// Keep the assigned kind for the life of the cohort, including when
		// earlier evidence changes its title and position.
		rows, err := tx.QueryContext(ctx, `INSERT INTO personalize_recommendation_days
   (day, kind, user_id, hub_id, app, title, position, first_at) VALUES `+recommendationValues(len(chunk), 8)+
			` ON CONFLICT(day, user_id, hub_id, app) DO UPDATE SET
     title = CASE WHEN `+earlierRecommendationExposureSQL+` THEN excluded.title ELSE personalize_recommendation_days.title END,
     position = CASE WHEN `+earlierRecommendationExposureSQL+` THEN excluded.position ELSE personalize_recommendation_days.position END,
     first_at = CASE WHEN `+earlierRecommendationExposureSQL+` THEN excluded.first_at ELSE personalize_recommendation_days.first_at END
     RETURNING day, user_id, hub_id, app, kind`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var cohort recommendationCohort
			var kind string
			if err := rows.Scan(&cohort.day, &cohort.user, &cohort.hub, &cohort.app, &kind); err != nil {
				rows.Close()
				return err
			}
			canonical[cohort] = kind
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	observations := slices.SortedFunc(maps.Keys(evidence), func(a, b observedItem) int {
		return cmp.Or(cmp.Compare(a.user, b.user), cmp.Compare(a.key, b.key), cmp.Compare(a.at, b.at),
			compareRecommendationCohort(a.recommendationCohort, b.recommendationCohort), cmp.Compare(a.session, b.session))
	})
	for chunk := range slices.Chunk(observations, 100) {
		args := make([]any, 0, len(chunk)*9)
		for _, obs := range chunk {
			placement := evidence[obs]
			args = append(args, obs.user, int64(obs.key), obs.at, obs.day, obs.hub, obs.app, obs.session, placement.kind, placement.rank)
		}
		if err := writeRecommendationObservations(ctx, tx, args); err != nil {
			return err
		}
	}

	titles := map[recommendationTitleDay]int{}
	entryKeys := slices.SortedFunc(maps.Keys(entries), func(a, b recommendationEntry) int {
		return cmp.Or(cmp.Compare(a.user, b.user), cmp.Compare(a.key, b.key), compareRecommendationCohort(a.recommendationCohort, b.recommendationCohort))
	})
	for chunk := range slices.Chunk(entryKeys, 100) {
		args := make([]any, 0, len(chunk)*7)
		for _, entry := range chunk {
			seen := entries[entry]
			args = append(args, entry.user, int64(entry.key), entry.day, entry.hub, entry.app, seen.at, seen.rank)
		}
		insert := `INSERT INTO personalize_recommendation_entries
			(user_id, item_key, day, hub_id, app, last_at, rank) VALUES `
		conflict := ` ON CONFLICT(user_id, item_key, day, hub_id, app) `
		rows, err := tx.QueryContext(ctx, insert+recommendationValues(len(chunk), 7)+conflict+
			`DO NOTHING RETURNING user_id, item_key, day, hub_id, app`, args...)
		if err != nil {
			return err
		}
		fresh := make(map[recommendationEntry]bool, len(chunk))
		for rows.Next() {
			var entry recommendationEntry
			if err := rows.Scan(&entry.user, &entry.key, &entry.day, &entry.hub, &entry.app); err != nil {
				rows.Close()
				return err
			}
			fresh[entry] = true
			if kind, ok := canonical[entry.recommendationCohort]; ok {
				titles[recommendationTitleDay{kind, entry.day, entry.user, entry.key}]++
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		// Refresh attribution evidence for repeated deliveries without
		// creating new row or title impressions.
		args = args[:0]
		for _, entry := range chunk {
			if !fresh[entry] {
				seen := entries[entry]
				args = append(args, entry.user, int64(entry.key), entry.day, entry.hub, entry.app, seen.at, seen.rank)
			}
		}
		if len(args) > 0 {
			_, err := tx.ExecContext(ctx, insert+recommendationValues(len(args)/7, 7)+conflict+
				`DO UPDATE SET last_at = excluded.last_at, rank = excluded.rank
				WHERE personalize_recommendation_entries.last_at < excluded.last_at
				   OR (personalize_recommendation_entries.last_at = excluded.last_at
				       AND personalize_recommendation_entries.rank > excluded.rank)`, args...)
			if err != nil {
				return err
			}
		}
	}

	ordered := slices.SortedFunc(maps.Keys(titles), func(a, b recommendationTitleDay) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.day, b.day), cmp.Compare(a.user, b.user), cmp.Compare(a.key, b.key))
	})
	for chunk := range slices.Chunk(ordered, 100) {
		args := make([]any, 0, len(chunk)*5)
		for _, title := range chunk {
			args = append(args, title.kind, title.day, title.user, int64(title.key), titles[title])
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO personalize_recommendation_titles
			(kind, day, user_id, item_key, impressions) VALUES `+recommendationValues(len(chunk), 5)+
			` ON CONFLICT(kind, day, user_id, item_key) DO UPDATE SET
			impressions = personalize_recommendation_titles.impressions + excluded.impressions`, args...)
		if err != nil {
			return err
		}
	}
	return nil
}

// Ties use the lower position, then the title. Legacy
// cohorts with no recorded first timestamp keep their original position.
func earlierRecommendationExposure(a, b recommendationExposure) bool {
	return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.position, b.position), cmp.Compare(a.title, b.title), cmp.Compare(a.kind, b.kind)) < 0
}

const earlierRecommendationExposureSQL = `(excluded.first_at < personalize_recommendation_days.first_at OR
 (excluded.first_at = personalize_recommendation_days.first_at AND
 (excluded.position < personalize_recommendation_days.position OR
  (excluded.position = personalize_recommendation_days.position AND excluded.title < personalize_recommendation_days.title))))`

func writeRecommendationObservations(ctx context.Context, tx *sql.Tx, args []any) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO personalize_recommendation_observations
  (user_id, item_key, observed_at, day, hub_id, app, session_id, kind, rank) VALUES `+recommendationValues(len(args)/9, 9)+
		` ON CONFLICT(user_id, item_key, observed_at, hub_id, app, session_id) DO UPDATE SET kind=excluded.kind, rank=excluded.rank
   WHERE excluded.rank < personalize_recommendation_observations.rank OR
    (excluded.rank = personalize_recommendation_observations.rank AND excluded.kind < personalize_recommendation_observations.kind)`, args...)
	return err
}

func compareRecommendationCohort(a, b recommendationCohort) int {
	return cmp.Or(cmp.Compare(a.day, b.day), cmp.Compare(a.user, b.user), cmp.Compare(a.hub, b.hub), cmp.Compare(a.app, b.app))
}

// recommendationValues builds a placeholder list for a bounded write batch.
func recommendationValues(rows, width int) string {
	tuple := "(" + placeholders(width) + ")"
	return strings.Repeat(tuple+",", rows-1) + tuple
}

type recommendationMatch struct {
	recommendationCohort
	kind, cohortKind, session string
	item                      int64
	at                        int64
	rank                      int
}

const liveRecommendationEvidence = `SELECT day, hub_id, app, item_key, kind, observed_at, rank, session_id
 FROM personalize_recommendation_observations`

// Older installations retain only the latest observation per daily entry.
const legacyRecommendationEvidence = `SELECT e.day, e.hub_id, e.app, e.item_key,
 COALESCE(d.kind, i.kind, ''), e.last_at AS observed_at, e.rank, '' AS session_id
 FROM personalize_recommendation_entries e
 LEFT JOIN personalize_recommendation_days d USING (day, user_id, hub_id, app)
 LEFT JOIN personalize_item_impressions i USING (day, user_id, hub_id, item_key)
 WHERE e.user_id = ? AND e.item_key IN (%s) AND e.last_at BETWEEN ? AND ?
 AND NOT EXISTS (SELECT 1 FROM personalize_recommendation_observations o
  WHERE o.user_id=e.user_id AND o.item_key=e.item_key AND o.observed_at=e.last_at
  AND o.hub_id=e.hub_id AND o.app=e.app)`

func (s *sqlStore) matchRecommendation(ctx context.Context, tx *sql.Tx, p playRecord, keys []core.RatingKey,
	app core.Protocol, fromDay int, historical bool) (recommendationMatch, error) {
	match := recommendationMatch{recommendationCohort: recommendationCohort{user: p.userID}}
	if len(keys) == 0 {
		return match, nil
	}
	since := p.started.Add(-attributionWindow)
	keyArgs := []any{p.userID}
	for _, key := range keys {
		keyArgs = append(keyArgs, int64(key))
	}
	in := placeholders(len(keys))
	args := append(slices.Clone(keyArgs), ms(since), ms(p.started))
	query := liveRecommendationEvidence + ` WHERE user_id = ? AND item_key IN (` + in + `) AND observed_at BETWEEN ? AND ?`
	if historical {
		query = fmt.Sprintf(historicalRecommendationEvidence, in)
		args = append([]any{ms(p.started)}, keyArgs...)
		args = append(args, p.hubID, p.kind, max(fromDay, dayOf(since, s.loc)), dayOf(p.started, s.loc),
			ms(since), ms(p.started), ms(p.started), ms(since))
	} else {
		query += ` UNION ALL ` + fmt.Sprintf(legacyRecommendationEvidence, in)
		args = append(args, keyArgs...)
		args = append(args, ms(since), ms(p.started))
		query += ` UNION ALL SELECT day,hub_id,app,item_key,kind,observed_at,rank,session_id
		  FROM personalize_home_items WHERE user_id=? AND item_key IN (` + in + `) AND observed_at BETWEEN ? AND ?`
		args = append(args, keyArgs...)
		args = append(args, ms(since), ms(p.started))
	}
	query = `SELECT m.day,m.hub_id,m.app,m.item_key,m.kind,m.observed_at,m.rank,m.session_id,COALESCE(d.kind,'')
  FROM (` + query + `) m LEFT JOIN personalize_report_cohorts d
  ON d.day=m.day AND d.user_id=? AND d.hub_id=m.hub_id AND d.app=m.app`
	args = append(args, p.userID)
	// An unspecified playback app can match live evidence from any app.
	// An unrecognized explicit origin matches only the live "other" bucket.
	// Unknown historical devices are confined to historical reconstruction.
	if app != "" {
		query += ` WHERE m.app = ?`
		args = append(args, recommendationApp(app))
	}
	err := tx.QueryRowContext(ctx, query+` ORDER BY m.observed_at DESC,m.rank,m.hub_id,m.app,m.item_key,m.session_id LIMIT 1`, args...).
		Scan(&match.day, &match.hub, &match.app, &match.item, &match.kind, &match.at, &match.rank, &match.session, &match.cohortKind)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return match, err
}

func (s *sqlStore) recordRecommendationStart(ctx context.Context, tx *sql.Tx, p *playRecord, match recommendationMatch) error {
	if match.cohortKind != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO personalize_recommendation_days
		  (day,user_id,hub_id,app,kind,title,position,first_at)
		  SELECT day,user_id,hub_id,app,kind,title,position,observed_at FROM personalize_home_cohorts
		  WHERE day=? AND user_id=? AND hub_id=? AND app=?
		  ON CONFLICT(day,user_id,hub_id,app) DO NOTHING`, match.day, match.user, match.hub, match.app); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE personalize_recommendation_days SET play_id = ?
			WHERE day = ? AND user_id = ? AND hub_id = ? AND app = ? AND play_id = 0`,
			p.id, match.day, match.user, match.hub, match.app)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n > 0 {
			p.recommendation = match
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO personalize_recommendation_titles(kind,day,user_id,item_key,plays)
			VALUES (?,?,?,?,1) ON CONFLICT(kind,day,user_id,item_key) DO UPDATE SET plays=personalize_recommendation_titles.plays+1`,
			match.cohortKind, match.day, match.user, match.item)
		if err != nil {
			return err
		}
	}
	return s.countRecommendationStart(ctx, tx, p.started, p.userID, match.cohortKind != "")
}

func (s *sqlStore) countRecommendationStart(ctx context.Context, tx *sql.Tx, at time.Time, user int64, attributed bool) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO personalize_recommendation_starts (day, user_id, starts, attributed)
		VALUES (?, ?, 1, ?) ON CONFLICT(day, user_id) DO UPDATE SET
		starts = personalize_recommendation_starts.starts + 1,
		attributed = personalize_recommendation_starts.attributed + excluded.attributed`,
		dayOf(at, s.loc), user, store.BoolInt(attributed))
	return err
}

func (s *sqlStore) insertDeliveredPlay(ctx context.Context, play deliveredPlay) error {
	tx, err := store.WorkDB(ctx, s.db).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO personalize_recommendation_deliveries (id, day, user_id)
		VALUES (?, ?, ?) ON CONFLICT(id) DO NOTHING`, play.id, dayOf(play.started, s.loc), play.viewer)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	// Positive IDs point to tracked timeline sessions. A delivered start
	// converts an exposure with an unknown completion and watch duration.
	p := playRecord{id: -1, userID: play.viewer, started: play.started}
	match, err := s.matchRecommendation(ctx, tx, p, attributionKeys(play.key), play.app, 0, false)
	if err != nil {
		return err
	}
	if err := s.recordRecommendationStart(ctx, tx, &p, match); err != nil {
		return err
	}
	return tx.Commit()
}

func updateRecommendationPlay(ctx context.Context, tx *sql.Tx, p *playRecord) error {
	m := p.recommendation
	if m.day == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE personalize_recommendation_days SET completed = ?, watched_ms = ?
		WHERE day = ? AND user_id = ? AND hub_id = ? AND app = ? AND play_id = ?`,
		store.BoolInt(p.completed), p.watched().Milliseconds(), m.day, m.user, m.hub, m.app, p.id)
	return err
}
