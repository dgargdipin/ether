package dvr

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/store"
)

const recordingIdentityBackfill = "livetv_dvr_recording_identity"
const recordingIdentityTable = `CREATE TABLE IF NOT EXISTS livetv_dvr_identity_pending(id INTEGER PRIMARY KEY CHECK(id=1));`
const recordingIdentityPending = `SELECT EXISTS(SELECT 1 FROM livetv_dvr_identity_pending WHERE id=1)`

func init() {
	store.Register(component, 7, recordingIdentityTable+
		`INSERT INTO livetv_dvr_identity_pending(id) VALUES(1);`+store.BackfillPending(recordingIdentityBackfill))
	// Install the table too on databases that ran the original migration.
	// Only databases still owing its work get the pending row.
	store.Register(component, 11, recordingIdentityTable)
	store.RegisterBackfill(recordingIdentityBackfill, component, 7, recordingIdentityChunk(false), recordingIdentityChunk(true))
	// Logical backups keep the pending row, so importing one made midway
	// through a backfill completes any remaining recording identities.
	store.RegisterRestore(recordingIdentityBackfill, func(_ context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return restoreRecordingIdentity, nil
	})
}

// Rewrite the indexed keys from saved programme facts in bounded batches.
// A title-only alias could suppress another show or a different remake.
func recordingIdentityChunk(postgres bool) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		limit := store.ChunkRows(ctx, 64)
		query := `SELECT id,match_key,data FROM livetv_dvr_recordings WHERE id>? ORDER BY id LIMIT ?`
		if postgres {
			// Retention and recording updates may change the payload
			// while the backfill runs. Rewrite only the row we locked.
			query += ` FOR UPDATE`
		}
		rows, err := tx.QueryContext(ctx, query, cursor, limit)
		if err != nil {
			return "", false, err
		}
		var changed []Recording
		var count int
		for rows.Next() {
			var id, oldKey string
			var data []byte
			if err := rows.Scan(&id, &oldKey, &data); err != nil {
				rows.Close()
				return "", false, err
			}
			cursor = id
			count++
			var rec Recording
			if err := json.Unmarshal(data, &rec); err != nil {
				rows.Close()
				return "", false, err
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
			return "", false, err
		}
		if err := rows.Close(); err != nil {
			return "", false, err
		}
		for _, rec := range changed {
			data, err := json.Marshal(rec)
			if err != nil {
				return "", false, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE livetv_dvr_recordings SET match_key=?, data=? WHERE id=?`, rec.MatchKey, string(data), rec.ID); err != nil {
				return "", false, err
			}
			if needsRecordingYearRefresh(rec) {
				// Refresh previously projected movies whose release year was lost.
				_, err := tx.ExecContext(ctx, `INSERT INTO livetv_dvr_projection(id,data,deleted) VALUES(?,?,0)
ON CONFLICT(id) DO UPDATE SET revision=livetv_dvr_projection.revision+1,data=excluded.data,deleted=0`, rec.ID, string(data))
				if err != nil {
					return "", false, err
				}
			}
		}
		done := count < limit
		if done {
			_, err = tx.ExecContext(ctx, `DELETE FROM livetv_dvr_identity_pending WHERE id=1`)
		}
		return cursor, done, err
	}
}

func restoreRecordingIdentity(ctx context.Context, tx *sql.Tx) error {
	if !store.RestoreImportedTable(ctx, "livetv_dvr_recordings") {
		return nil
	}
	pending := store.RestoreSourceVersion(ctx, component) < 7
	if !pending {
		if err := tx.QueryRowContext(ctx, recordingIdentityPending).Scan(&pending); err != nil {
			return err
		}
	}
	if !pending {
		return nil
	}
	chunk := recordingIdentityChunk(store.RestoreDialect(ctx) == store.Postgres)
	for cursor := ""; ; {
		next, done, err := chunk(ctx, tx, cursor)
		if err != nil || done {
			return err
		}
		cursor = next
	}
}

func needsRecordingYearRefresh(rec Recording) bool {
	return rec.Programme.ReleasedMS < 0 && rec.Programme.IsMovie() &&
		(rec.Status == JobCompleted || rec.Status == JobPartial)
}
