package trakt

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
)

// RekeyProgress moves established remote bindings alongside the watch state
// they describe. Unmatched rows still have to resolve their own provider IDs.
// Call it before moving watch state in the same transaction.
func RekeyProgress(ctx context.Context, tx *sql.Tx, ranges []core.TitleKeyRange) error {
	for _, r := range ranges {
		if r.Delta == 0 {
			continue
		}
		// A check that read these bindings before the rematch must discard
		// that work. The check's write guard locks the same viewer token.
		if _, err := tx.ExecContext(ctx, `UPDATE trakt_tokens SET progress_lease=0
			WHERE progress_lease<>0 AND user_id IN (SELECT user_id FROM trakt_progress_item
				WHERE rating_key BETWEEN ? AND ? AND rating_key<>0)`, r.First, r.Last); err != nil {
			return fmt.Errorf("title match: Trakt check: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE trakt_progress_item SET rating_key=rating_key+?, binding_rekeyed=1
			WHERE rating_key BETWEEN ? AND ? AND rating_key<>0`, r.Delta, r.First, r.Last); err != nil {
			return fmt.Errorf("title match: Trakt progress: %w", err)
		}
	}
	return nil
}
