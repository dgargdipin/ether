package dvr

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register(component, 7, "")
	store.RegisterApply(component, 7, migrateRecordingIdentity)
}

// Backfill the indexed keys from saved programme facts. A title-only alias
// could suppress a different show with the same name or a different remake.
func migrateRecordingIdentity(ctx context.Context, tx *sql.Tx) error {
	var after string
	for {
		rows, err := tx.QueryContext(ctx, `SELECT id,match_key,data FROM livetv_dvr_recordings WHERE id>? ORDER BY id LIMIT 256`, after)
		if err != nil {
			return err
		}
		var changed []Recording
		count := 0
		for rows.Next() {
			var id, oldKey string
			var data []byte
			if err := rows.Scan(&id, &oldKey, &data); err != nil {
				rows.Close()
				return err
			}
			after = id
			count++
			var rec Recording
			if err := json.Unmarshal(data, &rec); err != nil {
				rows.Close()
				return err
			}
			if rec.Programme.Start.IsZero() {
				continue
			}
			if key := EpisodeKey(rec.Programme); key != oldKey || needsRecordingYearRefresh(rec) {
				rec.ID, rec.MatchKey = id, key
				changed = append(changed, rec)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, rec := range changed {
			data, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE livetv_dvr_recordings SET match_key=?, data=? WHERE id=?`, rec.MatchKey, string(data), rec.ID); err != nil {
				return err
			}
			if needsRecordingYearRefresh(rec) {
				// Refresh previously projected movies whose release year was lost.
				_, err := tx.ExecContext(ctx, `INSERT INTO livetv_dvr_projection(id,data,deleted) VALUES(?,?,0)
ON CONFLICT(id) DO UPDATE SET revision=livetv_dvr_projection.revision+1,data=excluded.data,deleted=0`, rec.ID, string(data))
				if err != nil {
					return err
				}
			}
		}
		if count < 256 {
			return nil
		}
	}
}

func needsRecordingYearRefresh(rec Recording) bool {
	return rec.Programme.ReleasedMS < 0 && rec.Programme.IsMovie() &&
		(rec.Status == JobCompleted || rec.Status == JobPartial)
}
