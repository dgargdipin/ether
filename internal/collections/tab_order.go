package collections

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("collections", 28, `
ALTER TABLE collections_specs ADD COLUMN app_position BIGINT NOT NULL DEFAULT 9223372036854775807;
CREATE INDEX collections_specs_app_position ON collections_specs(app_position,created_at,id);
INSERT INTO collections_meta(k,v) VALUES('tab_order','existing');
`)
}

func (s *Service) CollectionTabOrder(ctx context.Context) (core.CollectionTabOrder, error) {
	var mode core.CollectionTabOrder
	err := s.db.QueryRowContext(ctx, `SELECT v FROM collections_meta WHERE k='tab_order'`).Scan(&mode)
	return mode, err
}

func (s *Service) SetCollectionTabOrder(ctx context.Context, mode core.CollectionTabOrder, ids []string) error {
	if !mode.Valid() || (ids != nil && mode != core.CollectionOrderCustom) {
		return &ValidationError{Fields: map[string]string{"mode": "Choose a collection order"}}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Take the singleton write lock before reading or replacing positions.
	var previous core.CollectionTabOrder
	if err := tx.QueryRowContext(ctx, `UPDATE collections_meta SET v=v WHERE k='tab_order' RETURNING v`).Scan(&previous); err != nil {
		return err
	}
	if mode == core.CollectionOrderCustom && ids == nil {
		var hasPositions bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM collections_specs WHERE app_position<9223372036854775807)`).Scan(&hasPositions); err != nil {
			return err
		}
		if !hasPositions {
			order := store.CollectionOrderSQL(store.DialectOf(s.db), core.CollectionOrderRequest{Mode: previous})
			if _, err := tx.ExecContext(ctx, `WITH positions AS (
				SELECT id, ROW_NUMBER() OVER (`+order+`) AS position FROM collections_specs
			)
			UPDATE collections_specs SET app_position=positions.position FROM positions WHERE positions.id=collections_specs.id`); err != nil {
				return err
			}
		}
	}
	if ids != nil {
		// A collection created while the console had the list open retains
		// its place at the end. Removed IDs can safely be skipped.
		if _, err := tx.ExecContext(ctx, `UPDATE collections_specs SET app_position=9223372036854775807 WHERE app_position<>9223372036854775807`); err != nil {
			return err
		}
		seen := make(map[string]bool, len(ids))
		for index, id := range ids {
			if seen[id] || strings.TrimSpace(id) == "" {
				continue
			}
			seen[id] = true
			query := `UPDATE collections_specs SET app_position=? WHERE slug=? AND builtin=1`
			var key any = id
			if n, err := strconv.ParseInt(id, 10, 64); err == nil {
				query = `UPDATE collections_specs SET app_position=? WHERE id=?`
				key = n
			}
			if _, err := tx.ExecContext(ctx, query, index+1, key); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE collections_meta SET v=? WHERE k='tab_order'`, mode); err != nil {
		return err
	}
	if mode != previous || ids != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE collections_meta SET v=CAST(CAST(v AS BIGINT)+1 AS TEXT) WHERE k='tab_revision'`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Service) tabOrder(ctx context.Context) (core.CollectionOrderRequest, error) {
	if order := core.RequestedCollectionOrder(ctx); order.Mode.Valid() {
		return order, nil
	}
	mode, err := s.CollectionTabOrder(ctx)
	return core.CollectionOrderRequest{Mode: mode}, err
}

func (s *Service) orderedTabIDs(ctx context.Context, order core.CollectionOrderRequest) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM collections_specs`+store.CollectionOrderSQL(store.DialectOf(s.db), order))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Service) visitOrderedTabSpecs(ctx context.Context, order core.CollectionOrderRequest, user *core.User, typ core.MediaType, query string, batchSize int, after core.RatingKey, sharedOnly bool, visit func(*specRow) (bool, error)) (bool, error) {
	ids, err := s.orderedTabIDs(ctx, order)
	if err != nil {
		return false, err
	}
	if after != 0 {
		base, _ := after.CollectionSection()
		idx := slices.Index(ids, base.TMDB())
		if after.IsEphemeral() || base.Kind() != core.KindSmart || idx < 0 {
			return false, core.ErrNotAvailable
		}
		ids = ids[idx+1:]
	}
	for start := 0; start < len(ids); start += batchSize {
		rows, err := s.orderedSpecRows(ctx, ids[start:min(start+batchSize, len(ids))])
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if (!sharedOnly || row.owner == 0) && visible(row, user) && row.spec.BrowseInApps && typeMatches(row.spec, typ) &&
				(query == "" || strings.Contains(strings.ToLower(row.spec.Name), query)) {
				if stop, err := visit(row); stop || err != nil {
					return stop, err
				}
			}
		}
	}
	return false, nil
}

// OrderCollectionHeaders merges independently scoped media-type streams.
func (s *Service) OrderCollectionHeaders(ctx context.Context, cols []core.Collection) error {
	order, err := s.tabOrder(ctx)
	if err != nil {
		return err
	}
	ids, err := s.orderedTabIDs(ctx, order)
	if err != nil {
		return err
	}
	rank := make(map[int64]int, len(ids))
	for n, id := range ids {
		rank[id] = n + 1
	}
	position := func(c core.Collection) int {
		key, _ := c.Key.CollectionSection()
		if !key.IsEphemeral() && key.Kind() == core.KindSmart {
			if n := rank[key.TMDB()]; n != 0 {
				return n
			}
		}
		return len(ids) + 1
	}
	slices.SortStableFunc(cols, func(a, b core.Collection) int { return position(a) - position(b) })
	return nil
}

// OrderCollectionSpecs applies the same order that viewers see in apps.
func (s *Service) OrderCollectionSpecs(ctx context.Context, specs []core.CollectionSpec) error {
	mode, err := s.CollectionTabOrder(ctx)
	if err != nil {
		return err
	}
	ids, err := s.orderedTabIDs(ctx, core.CollectionOrderRequest{Mode: mode})
	if err != nil {
		return err
	}
	rank := make(map[int64]int, len(ids))
	for index, id := range ids {
		rank[id] = index
	}
	position := func(spec core.CollectionSpec) int {
		key, err := core.ParseRatingKey(spec.RatingKey)
		if err == nil {
			if n, ok := rank[key.TMDB()]; ok {
				return n
			}
		}
		return len(ids)
	}
	slices.SortStableFunc(specs, func(a, b core.CollectionSpec) int { return position(a) - position(b) })
	return nil
}
