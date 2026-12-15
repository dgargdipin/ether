package simkl

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
)

// RekeyTitle moves pending local completions in the title match transaction.
// Posts already reserved may reach SIMKL using the old key. Their responses
// cannot consume the moved event, which remains queued under the new key.
func RekeyTitle(ctx context.Context, tx *sql.Tx, ranges []core.TitleKeyRange) error {
	for _, r := range ranges {
		if r.Delta == 0 {
			continue
		}
		rows, err := tx.QueryContext(ctx, `DELETE FROM simkl_outbox WHERE rating_key BETWEEN ? AND ?
			RETURNING user_id,rating_key,watched_at`, r.First, r.Last)
		if err != nil {
			return err
		}
		type event struct{ user, key, at int64 }
		var moved []event
		for rows.Next() {
			var e event
			if err := rows.Scan(&e.user, &e.key, &e.at); err != nil {
				rows.Close()
				return err
			}
			moved = append(moved, e)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, e := range moved {
			if _, err := tx.ExecContext(ctx, `INSERT INTO simkl_outbox(user_id,rating_key,watched_at)
				VALUES(?,?,?) ON CONFLICT(user_id,rating_key,watched_at) DO NOTHING`,
				e.user, e.key+r.Delta, e.at); err != nil {
				return err
			}
		}
	}
	return nil
}
