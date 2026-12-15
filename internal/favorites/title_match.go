package favorites

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("favorites_title_match", "favorites")
	store.Register("favorites_title_match", 1, `
CREATE INDEX IF NOT EXISTS favorites_title_match ON favorites_items(kind,subject_id);
`)
}

// RekeyTitle moves title favorites and revises the affected viewers' mirrors
// in the same transaction. An existing destination keeps its position and date.
func (s *Service) RekeyTitle(ctx context.Context, tx *sql.Tx, ranges []core.TitleKeyRange) error {
	viewers := make(map[int64]bool)
	for _, r := range ranges {
		if r.Delta == 0 {
			continue
		}
		first, last := core.RatingKey(r.First).String(), core.RatingKey(r.Last).String()
		rows, err := tx.QueryContext(ctx, `DELETE FROM favorites_items
			WHERE kind='title' AND subject_id BETWEEN ? AND ?
			RETURNING viewer_id,subject_id,added_at,sort_order,role`, first, last)
		if err != nil {
			return err
		}
		type favorite struct {
			viewer, added, order int64
			id, role             string
		}
		var moved []favorite
		for rows.Next() {
			var row favorite
			if err := rows.Scan(&row.viewer, &row.id, &row.added, &row.order, &row.role); err != nil {
				rows.Close()
				return err
			}
			moved = append(moved, row)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, row := range moved {
			key, err := core.ParseRatingKey(row.id)
			if err != nil {
				return err
			}
			dest := (key + core.RatingKey(r.Delta)).String()
			if _, err := tx.ExecContext(ctx, `INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at,sort_order,role)
				VALUES(?,'title',?,?,?,?)
				ON CONFLICT(viewer_id,kind,subject_id) DO UPDATE SET role=excluded.role
				WHERE favorites_items.role='' AND excluded.role<>''`, row.viewer, dest, row.added, row.order, row.role); err != nil {
				return err
			}
			viewers[row.viewer] = true
		}
	}
	now := time.Now()
	if s != nil {
		now = s.o.Now()
	}
	for _, viewer := range slices.Sorted(maps.Keys(viewers)) {
		if err := advanceRevision(ctx, tx, viewer, KindTitle, now); err != nil {
			return err
		}
	}
	return nil
}
