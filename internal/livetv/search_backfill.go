package livetv

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

const searchRowsPerTurn = 128

type importedSearchBackfill struct {
	read       string
	statements []string
}

const currentSearchChannels = ` FROM input i JOIN livetv_channels c ON c.rowid=i.id AND CAST(c.data AS TEXT)=i.data`
const currentSearchProgrammes = ` FROM input i JOIN livetv_programmes p ON p.rowid=i.id AND CAST(p.data AS TEXT)=i.data`

var channelSearchBackfill = importedSearchBackfill{
	read: `SELECT rowid,CAST(data AS TEXT),
 livetv_search_channel_body(CAST(json_extract(data,'$.name') AS TEXT),CAST(json_extract(data,'$.number') AS TEXT),CAST(json_extract(data,'$.guideId') AS TEXT)),
 livetv_search_compact(CAST(json_extract(data,'$.name') AS TEXT)) || ' ' || livetv_search_compact(CAST(json_extract(data,'$.number') AS TEXT))
 FROM livetv_channels WHERE rowid>? ORDER BY rowid LIMIT ?`,
	statements: []string{
		`INSERT INTO livetv_search_channel_keys(id) SELECT c.id` + currentSearchChannels + ` WHERE true ON CONFLICT DO NOTHING`,
		`INSERT OR REPLACE INTO livetv_search_channels(rowid,id,body) SELECT k.docid,c.id,i.body` + currentSearchChannels + `
 JOIN livetv_search_channel_keys k ON k.id=c.id`,
		`INSERT OR REPLACE INTO livetv_search_channels_compact(rowid,id,body) SELECT k.docid,c.id,i.compact` + currentSearchChannels + `
 JOIN livetv_search_channel_keys k ON k.id=c.id`,
	},
}

var programmeSearchBackfill = importedSearchBackfill{
	read: `SELECT rowid,CAST(data AS TEXT),livetv_search_fold(
 coalesce(json_extract(data,'$.item.title'),'') || ' ' || coalesce(json_extract(data,'$.item.episodeTitle'),'') || ' ' || coalesce(json_extract(data,'$.item.summary'),'')), ''
 FROM livetv_programmes WHERE rowid>? ORDER BY rowid LIMIT ?`,
	statements: []string{
		`INSERT INTO livetv_search_programme_keys(source,channel,start) SELECT p.source_id,p.channel_id,p.start_ms` + currentSearchProgrammes + ` WHERE true ON CONFLICT DO NOTHING`,
		`INSERT OR REPLACE INTO livetv_search_programmes(rowid,source,channel,start,body) SELECT k.docid,p.source_id,p.channel_id,p.start_ms,i.body` + currentSearchProgrammes + `
 JOIN livetv_search_programme_keys k ON k.source=p.source_id AND k.channel=p.channel_id AND k.start=p.start_ms`,
	},
}

func (s *Service) backfillImportedSearch(ctx context.Context, work importedSearchBackfill) error {
	var last int64
	for {
		rows, err := s.o.DB.QueryContext(ctx, work.read, last, searchRowsPerTurn)
		if err != nil {
			return err
		}
		args := make([]any, 0, searchRowsPerTurn*4)
		for rows.Next() {
			var data, body, compact string
			if err := rows.Scan(&last, &data, &body, &compact); err != nil {
				rows.Close()
				return err
			}
			args = append(args, last, data, body, compact)
		}
		rows.Close()
		if err := rows.Err(); err != nil || len(args) == 0 {
			return err
		}
		input := `WITH input(id,data,body,compact) AS (VALUES ` + batchValues("(?,?,?,?)", len(args)/4) + `) `
		// Activation enables the import triggers before we read. If a
		// row changed or disappeared while we waited, its trigger has
		// already applied the change: don't reinsert our old result.
		if err := store.RunChunkTx(ctx, s.o.DB, func(tx *sql.Tx) error {
			for _, statement := range work.statements {
				if _, err := tx.ExecContext(ctx, input+statement, args...); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
}
