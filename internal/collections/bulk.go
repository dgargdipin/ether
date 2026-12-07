package collections

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("collections", 17, `
		ALTER TABLE collections_specs ADD COLUMN rebuild_queued INTEGER NOT NULL DEFAULT 0;
		CREATE INDEX collections_specs_rebuild_queue ON collections_specs(id) WHERE rebuild_queued=1;
	`)
}

// BulkAction applies a Studio action independently to each ID. Explicit
// rebuilds are coalesced until the refresh scheduler completes them.
func (s *Service) BulkAction(ctx context.Context, ids []string, action string) []error {
	results := make([]error, len(ids))
	seen := make(map[string]error, len(ids))
	changed := make(map[int64]struct{})
	for i, id := range ids {
		id = strings.TrimSpace(id)
		if err, ok := seen[id]; ok {
			results[i] = err
			continue
		}
		row, err := s.rowByID(ctx, id)
		if err == nil {
			// A built-in can be addressed by either its slug or numeric ID.
			canonical := row.publicID()
			if prior, ok := seen[canonical]; ok {
				err = prior
			} else {
				var mutated bool
				mutated, err = s.applyBulkAction(ctx, row, action)
				if mutated {
					changed[row.id] = struct{}{}
				}
				seen[canonical] = err
			}
		} else if action == "delete" && errors.Is(err, core.ErrNotFound) {
			err = nil
		}
		seen[id], results[i] = err, err
	}
	if len(changed) > 0 {
		s.forgetRowMemo(ctx)
		s.changedCollections(changed)
	}
	return results
}

func (s *Service) applyBulkAction(ctx context.Context, row *specRow, action string) (bool, error) {
	switch action {
	case "delete":
		err := s.deleteSpecRow(ctx, row)
		if errors.Is(err, core.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	case "rebuild":
		if _, dynamic := etherSource(row.spec); dynamic {
			return false, nil
		}
		res, err := s.db.ExecContext(ctx, `UPDATE collections_specs SET rebuild_queued=1 WHERE id=?`, row.id)
		if err == nil {
			if n, _ := res.RowsAffected(); n == 0 {
				err = core.ErrNotFound
			}
		}
		return false, err
	default:
		return false, fmt.Errorf("unknown collection action %q", action)
	}
}

func (s *Service) queuedRebuilds(ctx context.Context) (map[int64]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM collections_specs WHERE rebuild_queued=1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	queued := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		queued[id] = true
	}
	return queued, rows.Err()
}

func (s *Service) invalidateBuildIndex() {
	s.idx.invalidate()
	s.notify("index")
}
