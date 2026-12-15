package state

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type ancestryReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func childAncestry(ctx context.Context, db ancestryReader, key core.RatingKey) (show, parent core.RatingKey, err error) {
	show, parent, _, _, err = store.ChildCoordinates(ctx, db, key)
	return
}

func (s *State) allocatedAncestry(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.RatingKey, error) {
	out := map[core.RatingKey]core.RatingKey{}
	args := make([]any, 0, len(keys))
	for _, key := range keys {
		if key.Allocated() {
			args = append(args, key)
		}
	}
	for batch := range store.Chunks(args, 200) {
		rows, err := s.db.QueryContext(ctx, `SELECT key,show_key FROM catalog_allocated_child WHERE key IN (`+strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")+`)`, batch...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key, show core.RatingKey
			if err := rows.Scan(&key, &show); err != nil {
				rows.Close()
				return nil, err
			}
			out[key] = show
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
