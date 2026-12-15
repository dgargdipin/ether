package collections

import (
	"context"
	"strconv"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// This migration uses the same SQL on SQLite and PostgreSQL.
	store.Register("collections", 23, `
CREATE TABLE collections_console_favorites (
  user_id BIGINT NOT NULL,
  spec_id BIGINT NOT NULL REFERENCES collections_specs(id) ON DELETE CASCADE,
  PRIMARY KEY (user_id, spec_id)
);
CREATE INDEX collections_console_favorites_spec ON collections_console_favorites(spec_id);
`)
}

// CollectionFavorites returns the public IDs favorited by a console account.
func (s *Service) CollectionFavorites(ctx context.Context, userID int64) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.id, s.slug FROM collections_console_favorites f
JOIN collections_specs s ON s.id=f.spec_id WHERE f.user_id=?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	favorites := make(map[string]bool)
	for rows.Next() {
		var id int64
		var slug string
		if err := rows.Scan(&id, &slug); err != nil {
			return nil, err
		}
		if slug == "" {
			slug = strconv.FormatInt(id, 10)
		}
		favorites[slug] = true
	}
	return favorites, rows.Err()
}

// SetCollectionFavorite saves an account's preference without editing the collection.
func (s *Service) SetCollectionFavorite(ctx context.Context, userID int64, id string, favorite bool) error {
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return err
	}
	if favorite {
		_, err = s.db.ExecContext(ctx, `INSERT INTO collections_console_favorites (user_id,spec_id)
SELECT ?,id FROM collections_specs WHERE id=? ON CONFLICT (user_id,spec_id) DO NOTHING`, userID, row.id)
	} else {
		_, err = s.db.ExecContext(ctx, `DELETE FROM collections_console_favorites WHERE user_id=? AND spec_id=?`, userID, row.id)
	}
	return err
}
