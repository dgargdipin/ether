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
	where := ` FROM stats_plays WHERE ` + predicate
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
	err := db.QueryRowContext(ctx, `SELECT COUNT(*),CAST(COALESCE(SUM(completed),0) AS BIGINT),
		COUNT(DISTINCT user_id),CAST(COALESCE(SUM(watched_ms),0) AS BIGINT),CAST(COALESCE(SUM(bytes),0) AS BIGINT)`+where, args...).Scan(
		&out.Plays, &out.Completed, &out.UniqueViewers, &out.WatchedMS, &out.Bytes)
	if err != nil {
		return out, err
	}
	out.Titles, err = s.titleBuckets(ctx, db, where, args)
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

func (s *Service) titleBuckets(ctx context.Context, db historyReader, where string, args []any) ([]Bucket, error) {
	// Distinguish channels, known catalogue keys, and old rows with only a
	// title label. Use the latest nonempty name observed in the window.
	rows, err := db.QueryContext(ctx, `WITH period AS (
		SELECT channel_id, CASE WHEN channel_id='' AND rating_key>0 THEN rating_key ELSE 0 END AS title_key,
			CASE WHEN channel_id='' AND rating_key<=0 THEN title ELSE '' END AS fallback,
			CASE WHEN channel_id<>'' THEN COALESCE(NULLIF(channel_name,''),title) ELSE title END AS label,
			started,id,watched_ms,bytes`+where+`
	), ranked AS (
		SELECT *,ROW_NUMBER() OVER (PARTITION BY channel_id,title_key,fallback
			ORDER BY CASE WHEN label='' THEN 1 ELSE 0 END,started DESC,id DESC) AS label_rank FROM period
	)
	SELECT MAX(CASE WHEN label_rank=1 THEN label END),channel_id,title_key,COUNT(*),
		CAST(SUM(watched_ms) AS BIGINT),CAST(SUM(bytes) AS BIGINT)
	FROM ranked GROUP BY channel_id,title_key,fallback
	ORDER BY 4 DESC,5 DESC,1,2,3 LIMIT 366`, args...)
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

func (s *Service) viewerBuckets(ctx context.Context, where string, args []any) ([]Bucket, error) {
	rows, err := s.db.QueryContext(ctx, `WITH ranked AS (
		SELECT user_id,username,watched_ms,bytes,ROW_NUMBER() OVER (PARTITION BY user_id
			ORDER BY CASE WHEN username='' THEN 1 ELSE 0 END,started DESC,id DESC) AS label_rank`+where+`
	)
	SELECT user_id,MAX(CASE WHEN label_rank=1 THEN username END),COUNT(*),
		CAST(SUM(watched_ms) AS BIGINT),CAST(SUM(bytes) AS BIGINT)
	FROM ranked GROUP BY user_id ORDER BY 3 DESC,2,1 LIMIT 366`, args...)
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

// peakStreams measures interval overlap independently of the started-in-window
// play count. The three disjoint ranges use the start, end, and open-play indexes.
func (s *Service) peakStreams(ctx context.Context, out *Summary, user int64) error {
	since, until := out.Since.Unix(), out.Until.Unix()
	if since >= until {
		return nil
	}
	openEnd := min(s.opts.Now().Unix(), until)
	viewer := ""
	args := []any{since, until, since, since, since, store.BoolInt(openEnd > since), since, until, openEnd}
	if user != 0 {
		viewer = ` AND user_id=?`
		args = append(args, user)
	}
	// Group simultaneous edges before taking the running sum so adjacent
	// streams do not overlap.
	return s.db.QueryRowContext(ctx, `WITH candidates AS (
		SELECT * FROM stats_plays WHERE started>=? AND started<?
		UNION ALL
		SELECT * FROM stats_plays WHERE ended<>0 AND ended>? AND started<?
		UNION ALL
		SELECT * FROM stats_plays WHERE ended=0 AND started<? AND ?=1
	), bounds AS (
		SELECT CAST(? AS BIGINT) AS window_start, CAST(? AS BIGINT) AS window_end, CAST(? AS BIGINT) AS open_end
	), period AS (
		SELECT CASE WHEN started<window_start THEN window_start ELSE started END AS begin_at,
			CASE WHEN ended=0 THEN open_end WHEN ended>window_end THEN window_end ELSE ended END AS finish
		FROM candidates CROSS JOIN bounds WHERE `+summaryPlayFilter+viewer+`
	), edges AS (
		SELECT begin_at AS at,1 AS delta FROM period WHERE finish>begin_at
		UNION ALL
		SELECT finish AS at,-1 AS delta FROM period WHERE finish>begin_at
	), counts AS (
		SELECT SUM(SUM(delta)) OVER (ORDER BY at) AS active FROM edges GROUP BY at
	)
	SELECT CAST(COALESCE(MAX(active),0) AS BIGINT) FROM counts`, args...).Scan(&out.PeakStreams)
}
