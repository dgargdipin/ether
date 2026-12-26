package stats

import (
	"context"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

type HeatCell struct {
	Weekday   int   `json:"weekday"`
	Hour      int   `json:"hour"`
	Plays     int64 `json:"plays"`
	WatchedMS int64 `json:"watchedMs"`
}
type DailyDelivery struct {
	Label     string `json:"label"`
	Direct    int64  `json:"direct"`
	Transcode int64  `json:"transcode"`
	Bytes     int64  `json:"bytes"`
}

func (s *Service) activitySummary(ctx context.Context, out *Summary, where string, args []any, shift int) error {
	day := fmt.Sprintf("((started+%d)/86400)", shift)
	hour := fmt.Sprintf("((started+%d)/3600)%%24", shift)
	rows, err := s.db.QueryContext(ctx, `SELECT (`+day+`+4)%7,`+hour+`,CAST(SUM(plays) AS BIGINT),CAST(SUM(watched_ms) AS BIGINT)`+where+` GROUP BY 1,2 ORDER BY 1,2`, args...)
	if err != nil {
		return err
	}
	out.Heatmap = []HeatCell{}
	for rows.Next() {
		var cell HeatCell
		if err := rows.Scan(&cell.Weekday, &cell.Hour, &cell.Plays, &cell.WatchedMS); err != nil {
			rows.Close()
			return err
		}
		out.Heatmap = append(out.Heatmap, cell)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = s.db.QueryContext(ctx, `SELECT `+day+`,
 CAST(SUM(CASE WHEN delivery IN ('direct-play','direct-stream') THEN plays ELSE 0 END) AS BIGINT),
 CAST(SUM(CASE WHEN delivery IN ('transcode','audio-transcode') THEN plays ELSE 0 END) AS BIGINT),
 CAST(SUM(bytes) AS BIGINT)`+where+` GROUP BY 1 ORDER BY 1`, args...)
	if err != nil {
		return err
	}
	out.DailyDelivery = []DailyDelivery{}
	for rows.Next() {
		var day int64
		var delivery DailyDelivery
		if err := rows.Scan(&day, &delivery.Direct, &delivery.Transcode, &delivery.Bytes); err != nil {
			rows.Close()
			return err
		}
		delivery.Label = time.Unix(day*86400, 0).UTC().Format("2006-01-02")
		out.DailyDelivery = append(out.DailyDelivery, delivery)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	return nil
}

// catalogSummary joins the requested title buckets to current catalogue metadata.
func (s *Service) catalogSummary(ctx context.Context, out *Summary, user int64) error {
	// CROSS JOIN keeps SQLite's loop order anchored to the selected plays.
	// Otherwise its episode-type index can lead it to scan the entire episode
	// catalogue and then rescan plays for every episode, even for an empty day.
	// The equality in WHERE also keeps this valid SQL on PostgreSQL.
	titles, args := reportTitles.period(out.Since, out.Until, user, 3600)
	period := ` FROM ` + titles + ` CROSS JOIN catalog_titles t `
	if store.DialectOf(s.db) == store.SQLite {
		// Keep the integer primary-key lookup; a selective-looking type
		// index is still an episode scan for every selected play.
		period += `NOT INDEXED `
	}
	filter := ` WHERE t.key=period.rating_key AND period.channel_id=''`
	queries := []struct {
		query string
		dst   *[]Bucket
	}{
		{`SELECT COALESCE(NULLIF(MAX(show.title),''),MAX(t.show_title)),CAST(t.show_key AS TEXT),CAST(SUM(period.plays) AS BIGINT),CAST(COALESCE(SUM(period.watched_ms),0) AS BIGINT),CAST(COALESCE(SUM(period.bytes),0) AS BIGINT)` + period + ` LEFT JOIN catalog_titles show ON show.key=t.show_key ` + filter + ` AND t.type='episode' AND t.show_key<>0 GROUP BY t.show_key HAVING COALESCE(NULLIF(MAX(show.title),''),MAX(t.show_title))<>'' ORDER BY 3 DESC,1 LIMIT 10`, &out.Shows},
		{`SELECT g.genre,'',CAST(SUM(period.plays) AS BIGINT),CAST(COALESCE(SUM(period.watched_ms),0) AS BIGINT),CAST(COALESCE(SUM(period.bytes),0) AS BIGINT)` + period + ` JOIN catalog_genres g ON g.key=CASE WHEN t.type='episode' THEN t.show_key ELSE t.key END ` + filter + ` GROUP BY g.genre ORDER BY 3 DESC,1 LIMIT 10`, &out.Genres},
	}
	for _, q := range queries {
		*q.dst = []Bucket{}
		rows, err := s.db.QueryContext(ctx, q.query, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var b Bucket
			if err = rows.Scan(&b.Label, &b.Key, &b.Plays, &b.WatchedMS, &b.Bytes); err != nil {
				rows.Close()
				return err
			}
			*q.dst = append(*q.dst, b)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
