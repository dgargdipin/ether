package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

type searchProgrammeRow struct {
	id         string
	start, end int64
	raw        []byte
	body       string
}

func prepareSearchProgramme(p Programme) (searchProgrammeRow, error) {
	raw, err := json.Marshal(p)
	return searchProgrammeRow{p.ID, p.Start.UnixMilli(), p.End.UnixMilli(), raw,
		strings.Join([]string{p.Item.Title, p.Item.EpisodeTitle, p.Item.Summary}, " ")}, err
}

func (r searchProgrammeRow) write(ctx context.Context, tx *sql.Tx, viewer int64, channel string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO livetv_search_virtual(id,viewer_id,channel_id,start_ms,end_ms,data,body) VALUES(?,?,?,?,?,?,?) ON CONFLICT(id,viewer_id) DO UPDATE SET channel_id=excluded.channel_id,start_ms=excluded.start_ms,end_ms=excluded.end_ms,data=excluded.data,body=excluded.body`, r.id, viewer, channel, r.start, r.end, r.raw, r.body)
	return err
}

func writeSearchProgramme(ctx context.Context, tx *sql.Tx, viewer int64, channel string, p Programme) error {
	row, err := prepareSearchProgramme(p)
	if err != nil {
		return err
	}
	return row.write(ctx, tx, viewer, channel)
}

// Copy only already materialised, viewer-specific rundowns. No picker or
// schedule computation is permitted in search preparation.
func (s *Service) backfillPersonalSearch(ctx context.Context) error {
	now := s.o.Now()
	type entry struct {
		viewer            int64
		channel, day, raw string
		start             int64
		row               searchProgrammeRow
	}
	var last *entry
	for {
		query := `SELECT viewer_id,channel_id,day,start_ms,CAST(data AS TEXT) FROM livetv_personal_programmes WHERE end_ms>? AND start_ms<?`
		args := []any{now.UnixMilli(), now.Add(48 * time.Hour).UnixMilli()}
		if last != nil {
			query += ` AND (viewer_id,channel_id,day,start_ms)>(?,?,?,?)`
			args = append(args, last.viewer, last.channel, last.day, last.start)
		}
		rows, err := s.o.DB.QueryContext(ctx, query+` ORDER BY viewer_id,channel_id,day,start_ms LIMIT ?`, append(args, searchRowsPerTurn)...)
		if err != nil {
			return err
		}
		batch := make([]entry, 0, searchRowsPerTurn)
		for rows.Next() {
			var e entry
			if err = rows.Scan(&e.viewer, &e.channel, &e.day, &e.start, &e.raw); err != nil {
				break
			}
			var record personalProgrammeRecord
			if err = json.Unmarshal([]byte(e.raw), &record); err != nil {
				break
			}
			e.row, err = prepareSearchProgramme(record.Programme)
			if err != nil {
				break
			}
			batch = append(batch, e)
		}
		re := rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if re != nil {
			return re
		}
		if len(batch) == 0 {
			return nil
		}
		if err := store.RunBackgroundTx(ctx, s.o.DB, func(tx *sql.Tx) error {
			for _, e := range batch {
				var current bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_personal_programmes
 WHERE viewer_id=? AND channel_id=? AND day=? AND start_ms=? AND CAST(data AS TEXT)=?)`,
					e.viewer, e.channel, e.day, e.start, e.raw).Scan(&current); err != nil {
					return err
				}
				if current {
					if err := e.row.write(ctx, tx, e.viewer, e.channel); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			return err
		}
		last = &batch[len(batch)-1]
	}
}
