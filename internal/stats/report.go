package stats

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// ViewingReport describes plays that started during [Since, Until). Counters
// cover the whole window. Titles is a bounded breakdown.
type ViewingReport struct {
	Since         time.Time `json:"since"`
	Until         time.Time `json:"until"`
	Plays         int64     `json:"plays"`
	Completed     int64     `json:"completed"`
	UniqueViewers int       `json:"uniqueViewers"`
	WatchedMS     int64     `json:"watchedMs"`
	Bytes         int64     `json:"bytes"`
	Titles        []Bucket  `json:"titles"`
}

func init() {
	store.Register("stats_peak_streams", 1, `CREATE INDEX stats_plays_ended ON stats_plays(ended) WHERE ended<>0;`)
}

func reportPredicate(since, until time.Time, user int64, prefix string) (string, []any) {
	where := prefix + `started>=? AND ` + prefix + `started<? AND ` + summaryPlayFilter
	args := []any{since.Unix(), until.Unix()}
	if user != 0 {
		where += ` AND ` + prefix + `user_id=?`
		args = append(args, user)
	}
	return where, args
}

func (s *Service) Report(ctx context.Context, since, until time.Time, user int64) (ViewingReport, error) {
	out := ViewingReport{Since: since.Truncate(time.Second), Until: until.Truncate(time.Second)}
	predicate, args := reportPredicate(since, until, user, "")
	period, periodArgs := reportViewers.period(since, until, user, 3600)
	pending := s.pendingPlays()
	var db reportReader = s.db
	var tx *sql.Tx
	if len(pending) != 0 {
		var err error
		opts := &sql.TxOptions{ReadOnly: true}
		if store.DialectOf(s.db) == store.Postgres {
			opts.Isolation = sql.LevelRepeatableRead
		}
		tx, err = s.db.BeginTx(ctx, opts)
		if err != nil {
			return out, err
		}
		defer tx.Rollback()
		db = tx
	}
	err := db.QueryRowContext(ctx, `SELECT CAST(COALESCE(SUM(plays),0) AS BIGINT),CAST(COALESCE(SUM(completed),0) AS BIGINT),
		COUNT(DISTINCT user_id),CAST(COALESCE(SUM(watched_ms),0) AS BIGINT),CAST(COALESCE(SUM(bytes),0) AS BIGINT)`+` FROM `+period, periodArgs...).Scan(
		&out.Plays, &out.Completed, &out.UniqueViewers, &out.WatchedMS, &out.Bytes)
	if err != nil {
		return out, err
	}
	out.Titles, err = s.titleBuckets(ctx, db, since, until, user)
	if err != nil || tx == nil {
		return out, err
	}
	err = mergePendingReport(ctx, tx, &out, predicate, args, pending, user)
	return out, err
}

type reportReader interface {
	historyReader
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func mergePendingReport(ctx context.Context, tx *sql.Tx, out *ViewingReport, where string, args []any, pending []playSnapshot, user int64) error {
	addedViewers := make(map[int64]bool)
	titles := make(map[[3]string]int, len(out.Titles))
	for i, title := range out.Titles {
		titles[reportTitleID(title.ChannelID, title.Key, title.Label)] = i
	}
	for _, r := range pending {
		p := r.historyPlay()
		if p.Started < out.Since.Unix() || p.Started >= out.Until.Unix() || user != 0 && p.UserID != user ||
			r.p.Experience != nil && r.p.Experience.AttemptMS != nil ||
			r.measure.pictured == 0 && (r.measure.startFailed != 0 || p.Bytes == 0 && p.WatchedMS == 0 && !p.Completed) {
			continue
		}
		var updated, watched, bytes int64
		var completed bool
		err := tx.QueryRowContext(ctx, `SELECT updated,watched_ms,bytes,completed FROM stats_plays WHERE id=? AND `+where,
			append([]any{p.ID}, args...)...).Scan(&updated, &watched, &bytes, &completed)
		var plays int64
		if errors.Is(err, sql.ErrNoRows) {
			plays = 1
			if !addedViewers[p.UserID] {
				var exists bool
				err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stats_plays WHERE user_id=? AND `+where+`)`,
					append([]any{p.UserID}, args...)...).Scan(&exists)
				if err != nil {
					return err
				}
				if !exists {
					out.UniqueViewers++
				}
				addedViewers[p.UserID] = true
			}
		} else if err != nil {
			return err
		}
		if p.Updated < updated {
			continue
		}
		extraWatched, extraBytes := max(0, p.WatchedMS-watched), max(0, p.Bytes-bytes)
		out.Plays += plays
		out.WatchedMS += extraWatched
		out.Bytes += extraBytes
		if p.Completed && !completed {
			out.Completed++
		}
		if plays == 0 && extraWatched == 0 && extraBytes == 0 {
			continue
		}
		title := Bucket{ChannelID: p.ChannelID, Label: p.Title}
		if p.ChannelID != "" {
			title.Label = cmp.Or(p.ChannelName, p.Title)
		} else if p.Key > 0 {
			title.Key = strconv.FormatInt(p.Key, 10)
		}
		key := reportTitleID(title.ChannelID, title.Key, title.Label)
		i, ok := titles[key]
		if !ok {
			i = len(out.Titles)
			titles[key] = i
			out.Titles = append(out.Titles, title)
		}
		out.Titles[i].Plays += plays
		out.Titles[i].WatchedMS += extraWatched
		out.Titles[i].Bytes += extraBytes
	}
	slices.SortStableFunc(out.Titles, func(a, b Bucket) int {
		return cmp.Or(cmp.Compare(b.Plays, a.Plays), cmp.Compare(b.WatchedMS, a.WatchedMS), cmp.Compare(a.Label, b.Label))
	})
	out.Titles = out.Titles[:min(366, len(out.Titles))]
	return nil
}

func reportTitleID(channel, key, label string) [3]string {
	if channel != "" || key != "" {
		label = ""
	}
	return [3]string{channel, key, label}
}

func (s *Service) titleBuckets(ctx context.Context, db historyReader, since, until time.Time, user int64) ([]Bucket, error) {
	period, args := reportTitles.period(since, until, user, 3600)
	window, windowArgs := reportPredicate(since, until, user, "p.")
	rows, err := db.QueryContext(ctx, `WITH totals AS (
		SELECT channel_id,title_key,fallback,MIN(NULLIF(label,'')) AS first_label,MAX(NULLIF(label,'')) AS last_label,
			CAST(SUM(plays) AS BIGINT) AS plays,CAST(SUM(watched_ms) AS BIGINT) AS watched_ms,CAST(SUM(bytes) AS BIGINT) AS bytes
		FROM `+period+` GROUP BY channel_id,title_key,fallback
	)
	SELECT CASE WHEN first_label=last_label OR first_label IS NULL THEN COALESCE(first_label,'')
		ELSE (SELECT `+reportLabel+` FROM stats_plays p WHERE `+window+`
			AND p.channel_id=t.channel_id AND (`+reportTitleKey+`)=t.title_key AND (`+reportFallback+`)=t.fallback
			AND (`+reportLabel+`)<>''
			ORDER BY p.started DESC,p.id DESC LIMIT 1) END AS label,
		channel_id,title_key,plays,watched_ms,bytes FROM totals t ORDER BY 4 DESC,5 DESC,1,2,3 LIMIT 366`, append(args, windowArgs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Bucket{}
	for rows.Next() {
		var b Bucket
		var key int64
		if err := rows.Scan(&b.Label, &b.ChannelID, &key, &b.Plays, &b.WatchedMS, &b.Bytes); err != nil {
			return nil, err
		}
		if key > 0 {
			b.Key = strconv.FormatInt(key, 10)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Service) viewerBuckets(ctx context.Context, since, until time.Time, user int64) ([]Bucket, error) {
	period, args := reportViewers.period(since, until, user, 3600)
	window, windowArgs := reportPredicate(since, until, user, "p.")
	rows, err := s.db.QueryContext(ctx, `WITH totals AS (
		SELECT user_id,MIN(NULLIF(username,'')) AS first_name,MAX(NULLIF(username,'')) AS last_name,
			CAST(SUM(plays) AS BIGINT) AS plays,CAST(SUM(watched_ms) AS BIGINT) AS watched_ms,CAST(SUM(bytes) AS BIGINT) AS bytes
		FROM `+period+` GROUP BY user_id
	)
	SELECT user_id,CASE WHEN first_name=last_name OR first_name IS NULL THEN COALESCE(first_name,'')
		ELSE (SELECT p.username FROM stats_plays p WHERE `+window+`
			AND p.user_id=t.user_id AND p.username<>'' ORDER BY p.started DESC,p.id DESC LIMIT 1) END,
		plays,watched_ms,bytes FROM totals t ORDER BY 3 DESC,2,1 LIMIT 366`, append(args, windowArgs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Bucket{}
	for rows.Next() {
		var b Bucket
		var id int64
		if err := rows.Scan(&id, &b.Label, &b.Plays, &b.WatchedMS, &b.Bytes); err != nil {
			return nil, err
		}
		b.Key = strconv.FormatInt(id, 10)
		out = append(out, b)
	}
	return out, rows.Err()
}

// peakStreams combines the opening balance with transitions inside the
// requested window. Simultaneous ends and starts are summed before taking
// the peak so adjacent streams never overlap.
func (s *Service) peakStreams(ctx context.Context, out *Summary, user int64) error {
	since, until := out.Since.Unix(), out.Until.Unix()
	if since >= until {
		return nil
	}
	openEnd := min(s.opts.Now().Unix(), until)
	floor := floorReportBucket(since, 3600)
	viewer := ""
	var viewerArgs []any
	if user != 0 {
		viewer, viewerArgs = " AND user_id=?", []any{user}
	}
	args := []any{since, until, openEnd, floor, floor / 3600}
	for range 3 {
		args = append(args, viewerArgs...)
	}
	return s.db.QueryRowContext(ctx, `WITH bounds AS (
		SELECT CAST(? AS BIGINT) AS first_at,CAST(? AS BIGINT) AS last_at,
			CAST(? AS BIGINT) AS open_end,CAST(? AS BIGINT) AS floor_at,CAST(? AS BIGINT) AS floor_hour
	), opening AS (
		SELECT is_open,delta FROM stats_report_edge_hours CROSS JOIN bounds WHERE bucket<floor_hour`+viewer+`
		UNION ALL
		SELECT is_open,delta FROM stats_report_edges CROSS JOIN bounds WHERE bucket>=floor_at AND bucket<first_at`+viewer+`
	), window_edges AS (
		SELECT bucket,is_open,delta FROM stats_report_edges CROSS JOIN bounds
		WHERE bucket>=first_at AND bucket<last_at AND (is_open=0 OR bucket<open_end)`+viewer+`
	), edges AS (
		SELECT first_at AS at,COALESCE(SUM(delta),0) AS delta FROM bounds LEFT JOIN opening
			ON is_open=0 OR open_end>first_at GROUP BY first_at
		UNION ALL SELECT bucket,delta FROM window_edges
		UNION ALL
		SELECT open_end,-(COALESCE((SELECT SUM(delta) FROM opening WHERE is_open=1),0)+
			COALESCE((SELECT SUM(delta) FROM window_edges WHERE is_open=1),0))
		FROM bounds WHERE open_end>first_at AND open_end<last_at
	), counts AS (
		SELECT SUM(SUM(delta)) OVER (ORDER BY at) AS active FROM edges GROUP BY at
	)
	SELECT CAST(COALESCE(MAX(active),0) AS BIGINT) FROM counts`, args...).Scan(&out.PeakStreams)
}
