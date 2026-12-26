package personalize

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	homeImpressionWindow = 30 * time.Second
	homeWriteBatch       = 16
	maxHomeRowsPerWindow = 256
	maxHomeItemsPerRow   = 1000
	maxHomePendingItems  = 256_000
	homeRetryInitial     = 2 * time.Second
	homeRetryMax         = time.Minute
)

type homeWindowKey struct {
	viewer, window int64
}

type homeObservation struct {
	Day                                     int
	At                                      int64
	App, Session, Hub, Kind, Title, Surface string
	Position                                int
	Home, Recommendation                    bool
	Keys                                    []core.RatingKey
	Features                                []homeRankItem `json:",omitempty"`
}

func (o homeObservation) contentHash() [sha256.Size]byte {
	o.Day, o.At, o.Position = 0, 0, 0
	o.Session, o.Surface, o.Features = "", "", nil
	content, _ := json.Marshal(o)
	return sha256.Sum256(content)
}

type homeRankItem struct {
	Key, TasteKey     core.RatingKey
	Position, Version int
	Expires           int64
	Baseline          float32
	Features          []byte
}

// Capture the features of the same ranked page without sending it down the
// independent serve writer. These features share the impression window write.
func (e *Engine) attachHomeFeatures(imp *impression, user *core.User, hubs []core.Hub) {
	rs := e.rk
	if rs == nil {
		return
	}
	surface := e.surfaceOf(imp.hc, hubs)
	pass := rs.snapshotPass(user.ID, surface, imp.hc.Bucket())
	if pass == nil {
		return
	}
	imp.surface = surface
	rankedAt := imp.observationTime()
	signature := sha256.New()
	content, _ := json.Marshal([]any{imp.app, imp.hc.Bucket(), pass.generation})
	signature.Write(content)
	for _, row := range imp.rows {
		data, _ := json.Marshal([]any{row.hubID, row.position, row.keys})
		signature.Write(data)
	}
	key := sigKey{user.ID, surface, binary.LittleEndian.Uint64(signature.Sum(nil))}
	day := dailyKey{user.ID, dayOf(rankedAt, e.loc)}
	rs.mu.Lock()
	if prior, ok := rs.lastSig[key]; ok && !rankedAt.Before(prior.at) && rankedAt.Sub(prior.at) < serveRepeatWindow ||
		rs.daily[day] >= rs.opts.MaxServesPerDay {
		rs.mu.Unlock()
		return
	}
	if len(rs.lastSig) >= 4096 {
		for old := range rs.lastSig {
			delete(rs.lastSig, old)
			break
		}
	}
	if len(rs.daily) >= 4096 {
		for old := range rs.daily {
			if old.day != day.day {
				delete(rs.daily, old)
			}
		}
	}
	rs.lastSig[key] = lastServe{at: rankedAt}
	rs.daily[day]++
	rs.mu.Unlock()
	for i := range imp.rows {
		row := &imp.rows[i]
		if row.position >= rs.opts.LogRows || row.kind == KindContinue || row.kind == KindUpNext {
			continue
		}
		for j, key := range row.keys[:min(len(row.keys), rs.opts.LogItems)] {
			if sn := pass.snaps[featKey{row.hubID, key}]; sn != nil && !math.IsNaN(float64(sn.baseline)) && !math.IsInf(float64(sn.baseline), 0) {
				row.features = append(row.features, homeRankItem{key, tasteKey(key), j, rawFeatureVersion, ms(imp.observationTime().Add(rs.opts.Retention)), sn.baseline, encodeFeatures(sn.raw[:])})
			}
		}
	}
}

type homeWindow struct {
	rows   []homeObservation
	seen   map[[sha256.Size]byte]struct{}
	sealed bool
}

func (r *recorder) recordHome(imp impression) {
	key := homeWindowKey{imp.userID, r.now().UnixNano() / int64(homeImpressionWindow)}
	at := imp.observationTime()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	window := r.home[key]
	if window == nil {
		if len(r.home) >= cap(r.ch) {
			return
		}
		window = &homeWindow{seen: make(map[[sha256.Size]byte]struct{})}
		r.home[key] = window
	}
	// A play may have flushed this window early to attribute an immediate
	// start. Carry any newly changed shelves into the next timer batch.
	next := window
	if window.sealed {
		for next != nil && next.sealed {
			key.window++
			next = r.home[key]
		}
		if next == nil {
			if len(r.home) >= cap(r.ch) {
				return
			}
			next = &homeWindow{seen: make(map[[sha256.Size]byte]struct{})}
			r.home[key] = next
		}
	}
	for _, row := range imp.rows {
		if len(next.rows) >= maxHomeRowsPerWindow {
			break
		}
		keys := row.keys[:min(len(row.keys), maxHomeItemsPerRow)]
		if len(keys) == 0 {
			continue
		}
		if r.homePendingItems+len(keys) > maxHomePendingItems {
			break
		}
		obs := homeObservation{
			App: imp.app, Hub: row.hubID, Kind: row.kind, Title: row.title,
			Home: imp.home, Recommendation: !row.skipAnalytics && recommendationKind(row.kind), Keys: keys,
		}
		hash := obs.contentHash()
		if _, seen := window.seen[hash]; seen {
			continue
		}
		if _, seen := next.seen[hash]; seen {
			continue
		}
		next.seen[hash] = struct{}{}
		obs.Day, obs.At, obs.Session = dayOf(at, r.store.loc), ms(at), imp.hc.SessionID
		obs.Position, obs.Surface, obs.Features = row.position, imp.surface, row.features
		next.rows = append(next.rows, obs)
		r.homePendingItems += len(keys)
	}
}

// flushHome seals each selected window once and writes one packed row per
// viewer and window. The same prepared payload survives a transient failure.
func (r *recorder) flushHome(ctx context.Context, viewer int64) {
	shutdown := viewer == -1
	if !shutdown && time.Now().Before(r.homeRetryAt) {
		return
	}
	current := r.now().UnixNano() / int64(homeImpressionWindow)
	r.mu.Lock()
	batch := map[homeWindowKey]*homeWindow{}
	for key, window := range r.home {
		if viewer != -1 && (key.window > current || key.window == current && key.viewer != viewer) {
			continue
		}
		window.sealed = true
		if len(window.rows) != 0 {
			batch[key] = window
		} else if key.window < current {
			delete(r.home, key)
		}
	}
	r.mu.Unlock()
	keys := slices.Collect(maps.Keys(batch))
	for chunk := range slices.Chunk(keys, homeWriteBatch) {
		if err := r.writeHomeWindows(ctx, chunk, batch, current); err != nil {
			switch {
			case shutdown && r.homeRetryDelay <= homeRetryInitial:
				r.log.Error("personalize: could not save pending Home impressions before shutdown", "err", err)
			case !shutdown && ctx.Err() == nil:
				// The first failure starts the backoff. Report only if the retry also fails.
				if r.homeRetryDelay == homeRetryInitial {
					r.log.Error("personalize: Home impressions could not be saved; retries will continue", "err", err)
				}
				r.homeRetryDelay = min(max(homeRetryInitial, 2*r.homeRetryDelay), homeRetryMax)
				r.homeRetryAt = time.Now().Add(r.homeRetryDelay)
			}
			return
		}
	}
	if len(keys) != 0 {
		r.homeRetryAt = time.Time{}
		r.homeRetryDelay = 0
	}
}

func (r *recorder) writeHomeWindows(ctx context.Context, keys []homeWindowKey, batch map[homeWindowKey]*homeWindow, current int64) error {
	db := store.WorkDB(ctx, r.store.db)
	args := make([]any, 0, len(keys)*2)
	for _, key := range keys {
		args = append(args, key.viewer, key.window)
	}
	stored := map[homeWindowKey][]homeObservation{}
	// PostgreSQL would infer text for standalone VALUES parameters.
	values := strings.TrimSuffix(strings.Repeat("(CAST(? AS BIGINT),CAST(? AS BIGINT)),", len(keys)), ",")
	rows, err := db.QueryContext(ctx, `SELECT user_id,window_id,payload FROM personalize_home_impressions
		WHERE (user_id,window_id) IN (VALUES `+values+`)`, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key homeWindowKey
		var payload string
		var observations []homeObservation
		if err := rows.Scan(&key.viewer, &key.window, &payload); err != nil {
			rows.Close()
			return err
		}
		if err := json.Unmarshal([]byte(payload), &observations); err != nil {
			rows.Close()
			return err
		}
		stored[key] = observations
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}

	args = make([]any, 0, len(keys)*4)
	for _, key := range keys {
		window := batch[key]
		if prior, exists := stored[key]; exists {
			r.carryHomeChanges(key, window, prior, current)
			continue
		}
		payload, err := json.Marshal(window.rows)
		if err != nil {
			return err
		}
		at := window.rows[0].At
		for _, row := range window.rows[1:] {
			at = max(at, row.At)
		}
		args = append(args, key.viewer, key.window, at, string(payload))
	}
	if len(args) == 0 {
		return nil
	}
	written := make([]homeWindowKey, 0, len(args)/4)
	err = store.RetryWrite(ctx, time.Second, func(attempt context.Context) error {
		written = written[:0]
		rows, err := store.WorkDB(attempt, r.store.db).QueryContext(attempt, `INSERT INTO personalize_home_impressions
			(user_id, window_id, observed_at, payload) VALUES `+recommendationValues(len(args)/4, 4)+`
			ON CONFLICT(user_id, window_id) DO NOTHING RETURNING user_id,window_id`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key homeWindowKey
			if err := rows.Scan(&key.viewer, &key.window); err != nil {
				return err
			}
			written = append(written, key)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, key := range written {
		r.finishHomeWindow(key, batch[key], current)
	}
	return nil
}

// A concurrent server can win the window. Discard shelves it already
// recorded and retain any distinct shelves for the next available window.
func (r *recorder) carryHomeChanges(key homeWindowKey, window *homeWindow, stored []homeObservation, current int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	prior := make(map[[sha256.Size]byte]struct{}, len(stored))
	for _, observation := range stored {
		prior[observation.contentHash()] = struct{}{}
	}
	nextKey := homeWindowKey{key.viewer, max(key.window+1, current)}
	for r.home[nextKey] != nil && r.home[nextKey].sealed {
		nextKey.window++
	}
	next := r.home[nextKey]
	for _, observation := range window.rows {
		hash := observation.contentHash()
		if _, exists := prior[hash]; exists {
			continue
		}
		if next == nil {
			if len(r.home) >= cap(r.ch) {
				break
			}
			next = &homeWindow{seen: make(map[[sha256.Size]byte]struct{})}
			r.home[nextKey] = next
		}
		if len(next.rows) >= maxHomeRowsPerWindow {
			break
		}
		if _, exists := next.seen[hash]; exists {
			continue
		}
		next.seen[hash] = struct{}{}
		next.rows = append(next.rows, observation)
		r.homePendingItems += len(observation.Keys)
	}
	r.finishHomeWindow(key, window, current)
}

func (r *recorder) finishHomeWindow(key homeWindowKey, window *homeWindow, current int64) {
	for _, observation := range window.rows {
		r.homePendingItems -= len(observation.Keys)
	}
	window.rows = nil
	if key.window < current {
		delete(r.home, key)
	}
}

// Apply the existing ranker item cap during maintenance. Keep the packed
// exposure itself for recommendation reports and seen decay.
func pruneHomeRankFeatures(ctx context.Context, db *sql.DB, maxItems int) (int64, error) {
	if maxItems <= 0 {
		return 0, nil
	}
	var excess int64
	err := db.QueryRowContext(ctx, `SELECT
	  (SELECT COUNT(*) FROM personalize_serve_items) +
	  (SELECT COUNT(*) FROM personalize_home_rank_items) - ?`, maxItems).Scan(&excess)
	if err != nil || excess <= 0 {
		return 0, err
	}
	var removed int64
	for removed < excess {
		rows, err := db.QueryContext(ctx, `SELECT h.user_id,h.window_id,h.payload,counts.items FROM (
		  SELECT user_id,-serve_id AS window_id,COUNT(*) AS items,MIN(first_at) AS oldest
		  FROM personalize_home_rank_items GROUP BY user_id,serve_id
		  ORDER BY oldest LIMIT 16
		) counts JOIN personalize_home_impressions h USING(user_id,window_id) ORDER BY counts.oldest`)
		if err != nil {
			return removed, err
		}
		type packedFeatures struct {
			viewer, window, items int64
			payload               string
		}
		var windows []packedFeatures
		for rows.Next() {
			var window packedFeatures
			if err := rows.Scan(&window.viewer, &window.window, &window.payload, &window.items); err != nil {
				rows.Close()
				return removed, err
			}
			windows = append(windows, window)
		}
		err = rows.Err()
		rows.Close()
		if err != nil || len(windows) == 0 {
			return removed, err
		}
		for _, window := range windows {
			var observations []homeObservation
			if err := json.Unmarshal([]byte(window.payload), &observations); err != nil {
				return removed, err
			}
			for i := range observations {
				observations[i].Features = nil
			}
			payload, err := json.Marshal(observations)
			if err != nil {
				return removed, err
			}
			res, err := db.ExecContext(ctx, `UPDATE personalize_home_impressions SET payload=?
			  WHERE user_id=? AND window_id=? AND payload=?`, string(payload), window.viewer, window.window, window.payload)
			if err != nil {
				return removed, err
			}
			changed, err := res.RowsAffected()
			if err != nil {
				return removed, err
			}
			removed += changed * window.items
			if removed >= excess {
				break
			}
		}
	}
	return removed, nil
}

func init() {
	const table = `
CREATE TABLE personalize_home_impressions (
 user_id BIGINT NOT NULL,
 window_id BIGINT NOT NULL,
 observed_at BIGINT NOT NULL,
 payload TEXT NOT NULL,
 PRIMARY KEY(user_id, window_id)
);
CREATE INDEX personalize_home_impressions_retention ON personalize_home_impressions(observed_at);
CREATE TABLE personalize_home_rank_labels (
 user_id BIGINT NOT NULL,
 window_id BIGINT NOT NULL,
 observation BIGINT NOT NULL,
 item_pos BIGINT NOT NULL,
 label INTEGER NOT NULL,
 play_id BIGINT NOT NULL,
 play_started_at BIGINT NOT NULL,
 PRIMARY KEY(user_id, window_id, observation, item_pos),
 FOREIGN KEY(user_id, window_id) REFERENCES personalize_home_impressions(user_id, window_id)
  ON DELETE CASCADE ON UPDATE CASCADE
);
`
	const views = `
CREATE VIEW personalize_home_rows AS
 SELECT h.user_id, h.window_id, ROW_INDEX AS observation, CAST(ROW(Day) AS BIGINT) AS day, CAST(ROW(At) AS BIGINT) AS observed_at,
 ROW(App) AS app, ROW(Session) AS session_id, ROW(Hub) AS hub_id, ROW(Kind) AS kind,
 ROW(Title) AS title, CAST(ROW(Position) AS BIGINT) AS position,
 CASE WHEN ROW(Recommendation) IN ('true','1') THEN 1 ELSE 0 END AS recommendation,
 CASE WHEN ROW(Home) IN ('true','1') THEN 1 ELSE 0 END AS home,
 ROW(Keys) AS item_keys, ROW(Surface) AS surface, ROW(Features) AS features
 FROM personalize_home_impressions h ROWS_JOIN;
CREATE VIEW personalize_home_items AS
 SELECT r.*, CAST(ITEM_VALUE AS BIGINT) AS item_key, position * 1000 + ITEM_INDEX AS rank
 FROM personalize_home_rows r ITEMS_JOIN
 WHERE CAST(ITEM_VALUE AS BIGINT) <> 0;
CREATE VIEW personalize_home_cohorts AS
 SELECT day,user_id,hub_id,app,kind,title,CASE WHEN home=1 THEN position+1 ELSE 0 END AS position,observed_at
 FROM (
   SELECT r.*, ROW_NUMBER() OVER (
     PARTITION BY day,user_id,hub_id,app ORDER BY observed_at,position,title,kind
   ) AS first_row
   FROM personalize_home_rows r WHERE recommendation=1
 ) first_exposure WHERE first_row=1;
CREATE VIEW personalize_report_cohorts AS
 SELECT day,user_id,hub_id,app,kind,title,position,play_id,completed,watched_ms
 FROM personalize_recommendation_days
 UNION ALL
 SELECT h.day,h.user_id,h.hub_id,h.app,h.kind,h.title,h.position,0,0,0
 FROM personalize_home_cohorts h
 WHERE NOT EXISTS (SELECT 1 FROM personalize_recommendation_days d
   WHERE d.day=h.day AND d.user_id=h.user_id AND d.hub_id=h.hub_id AND d.app=h.app);
CREATE VIEW personalize_report_titles AS
 SELECT kind,day,user_id,item_key,impressions,plays FROM personalize_recommendation_titles
 UNION ALL
 SELECT c.kind,i.day,i.user_id,i.item_key,1,0
 FROM (SELECT DISTINCT day,user_id,hub_id,app,item_key FROM personalize_home_items) i
 JOIN personalize_report_cohorts c USING(day,user_id,hub_id,app)
 WHERE NOT EXISTS (SELECT 1 FROM personalize_recommendation_entries e
   WHERE e.day=i.day AND e.user_id=i.user_id AND e.hub_id=i.hub_id AND e.app=i.app AND e.item_key=i.item_key);
CREATE VIEW personalize_home_rank_items AS
 SELECT r.user_id, -r.window_id AS serve_id, r.observation, r.observed_at AS first_at,
 r.observed_at AS last_at, r.surface, r.app, r.session_id, r.hub_id, r.kind, r.position AS row_pos,
 CAST(FEATURE(Key) AS BIGINT) AS item_key, CAST(FEATURE(TasteKey) AS BIGINT) AS taste_key,
 CAST(FEATURE(Position) AS BIGINT) AS item_pos, CAST(FEATURE(Baseline) AS REAL) AS baseline,
 CAST(FEATURE(Version) AS BIGINT) AS fv, FEATURE_BYTES AS features
 FROM personalize_home_rows r FEATURES_JOIN
 WHERE CAST(FEATURE(Expires) AS BIGINT) >= CURRENT_MS;
CREATE VIEW personalize_rank_samples AS
 SELECT i.user_id,i.serve_id,0 AS observation,s.first_at,s.last_at,s.surface,s.app,s.session_id,
 i.hub_id,i.kind,i.row_pos,i.item_key,i.taste_key,i.item_pos,i.baseline,i.fv,i.features,i.label,i.play_id,i.play_started_at
 FROM personalize_serve_items i JOIN personalize_serves s ON s.id=i.serve_id
 UNION ALL
 SELECT i.*,COALESCE(l.label,CASE WHEN i.last_at < NEGATIVE_CUTOFF THEN 0 ELSE -1 END),
 COALESCE(l.play_id,0),COALESCE(l.play_started_at,0)
 FROM personalize_home_rank_items i LEFT JOIN personalize_home_rank_labels l
 ON l.user_id=i.user_id AND l.window_id=-i.serve_id AND l.observation=i.observation AND l.item_pos=i.item_pos;


`
	sqlite := strings.NewReplacer(
		"ROWS_JOIN", "CROSS JOIN json_each(h.payload) j",
		"ROW_INDEX", "j.key",
		"FEATURES_JOIN", "CROSS JOIN json_each(r.features) f",
		"NEGATIVE_CUTOFF", "(CAST(strftime('%s','now') AS BIGINT) * 1000 - "+strconv.FormatInt(attributionWindow.Milliseconds(), 10)+")",
		"CURRENT_MS", "(CAST(strftime('%s','now') AS BIGINT) * 1000)",
		"FEATURE_BYTES", "('base64:' || json_extract(f.value, '$.Features'))",
		"ITEMS_JOIN", "CROSS JOIN json_each(r.item_keys) k",
		"ITEM_VALUE", "k.value", "ITEM_INDEX", "k.key",
	)
	// Generate the JSON field expressions independently of SQL parentheses.
	expand := func(dialect store.Dialect) string {
		query := views
		for _, field := range []string{"Day", "At", "App", "Session", "Hub", "Kind", "Title", "Position", "Recommendation", "Home", "Keys", "Surface", "Features"} {
			expr := "CAST(json_extract(j.value, '$." + field + "') AS TEXT)"
			if dialect == store.Postgres {
				expr = "(j.value ->> '" + field + "')"
			}
			query = strings.ReplaceAll(query, "ROW("+field+")", expr)
		}
		for _, field := range []string{"Key", "TasteKey", "Position", "Baseline", "Version", "Expires"} {
			expr := "json_extract(f.value, '$." + field + "')"
			if dialect == store.Postgres {
				expr = "(f.value ->> '" + field + "')"
			}
			query = strings.ReplaceAll(query, "FEATURE("+field+")", expr)
		}
		if dialect == store.Postgres {
			return strings.NewReplacer(
				"ROWS_JOIN", "CROSS JOIN LATERAL json_array_elements(CAST(h.payload AS JSON)) WITH ORDINALITY j(value, ordinal)",
				"ROW_INDEX", "(j.ordinal - 1)",
				"FEATURES_JOIN", "CROSS JOIN LATERAL json_array_elements(CAST(r.features AS JSON)) f(value)",
				"NEGATIVE_CUTOFF", "(CAST(EXTRACT(EPOCH FROM CURRENT_TIMESTAMP) * 1000 AS BIGINT) - "+strconv.FormatInt(attributionWindow.Milliseconds(), 10)+")",
				"CURRENT_MS", "CAST(EXTRACT(EPOCH FROM CURRENT_TIMESTAMP) * 1000 AS BIGINT)",
				"FEATURE_BYTES", "decode(f.value ->> 'Features','base64')",
				"ITEMS_JOIN", "CROSS JOIN LATERAL json_array_elements_text(CAST(r.item_keys AS JSON)) WITH ORDINALITY k(value, ordinal)",
				"ITEM_VALUE", "k.value", "ITEM_INDEX", "(k.ordinal - 1)",
			).Replace(query)
		}
		return sqlite.Replace(query)
	}
	store.Register("personalize", 18, table+expand(store.SQLite))
	store.RegisterDialect("personalize", 18, store.Postgres, table+expand(store.Postgres))
}
