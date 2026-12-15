package localmedia

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

const videoResolutionSchema = `ALTER TABLE local_files ADD COLUMN video_resolution INTEGER NOT NULL DEFAULT 0;
CREATE INDEX local_files_video_resolution ON local_files(root_id,video_resolution,title_key)
 WHERE match_state='matched' AND title_key<>0 AND video_resolution>0;`

func init() {
	store.Register("localmedia", 15, videoResolutionSchema)
	store.RegisterApply("localmedia", 15, backfillVideoResolution)
}

func backfillVideoResolution(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, videoResolutionSchema); err != nil {
		return err
	}
	var after int64
	for {
		rows, err := tx.QueryContext(ctx, `SELECT id,probe FROM local_files
			WHERE id>? AND probe IS NOT NULL ORDER BY id LIMIT 500`, after)
		if err != nil {
			return err
		}
		type resolution struct {
			id   int64
			tier int
		}
		var batch []resolution
		for rows.Next() {
			var id int64
			var raw string
			if err := rows.Scan(&id, &raw); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, resolution{id, probeResolution(raw)})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, entry := range batch {
			if entry.tier > 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE local_files SET video_resolution=? WHERE id=?`, entry.tier, entry.id); err != nil {
					return err
				}
			}
			after = entry.id
		}
		if len(batch) < 500 {
			return nil
		}
	}
}
