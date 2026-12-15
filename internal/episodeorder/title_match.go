package episodeorder

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("episodeorder", 4, `CREATE INDEX episodeorder_preferences_show ON episodeorder_preferences(show_key);`)
}

// RekeyTitlePreferences moves viewer preferences and owner defaults in the
// binding transaction. The callback invalidates layouts after commit.
func (s *Service) RekeyTitlePreferences(ctx context.Context, tx *sql.Tx, old, next *core.Title) (func(), error) {
	afterCommit := func() {}
	if old.Type != core.TypeShow || old.Key == next.Key {
		return afterCommit, nil
	}
	// Save validates a group against the source TMDB show. Its membership
	// carries forward only when the provider show identity is unchanged.
	sameGroupOwner := old.IDs.TMDB > 0 && old.IDs.TMDB == next.IDs.TMDB
	_, err := tx.ExecContext(ctx, `INSERT INTO episodeorder_preferences(user_id,show_key,group_id,specials)
		SELECT user_id,?,CASE WHEN ?=1 THEN group_id ELSE '' END,specials
		FROM episodeorder_preferences WHERE show_key=?
		ON CONFLICT(user_id,show_key) DO NOTHING`, next.Key, store.BoolInt(sameGroupOwner), old.Key)
	if err != nil {
		return nil, err
	}
	deleted, err := tx.ExecContext(ctx, `DELETE FROM episodeorder_preferences WHERE show_key=?`, old.Key)
	if err != nil {
		return nil, err
	}
	n, err := deleted.RowsAffected()
	if s != nil && n > 0 {
		afterCommit = s.changed
	}
	return afterCommit, err
}
