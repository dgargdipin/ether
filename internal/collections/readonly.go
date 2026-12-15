package collections

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

// ErrSnapshotNotBuilt means the collection has no persisted build to inspect.
var ErrSnapshotNotBuilt = errors.New("collection snapshot has not been built")

// SnapshotList returns a bounded page of persisted collection specifications.
// It does not evaluate sources, expand franchises, or rebuild collection members.
func (s *Service) SnapshotList(ctx context.Context, offset, limit int) ([]core.Collection, error) {
	if offset < 0 {
		offset = 0
	}
	if limit < 1 || limit > 50 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+specCols+` FROM collections_specs ORDER BY builtin DESC,id ASC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]core.Collection, 0, limit)
	for rows.Next() {
		row, err := scanSpecRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, core.Collection{Key: row.key(), Title: row.spec.Name, Kind: "smart", Type: core.MediaType(row.spec.MediaType), ChildCount: row.itemCount})
	}
	return out, rows.Err()
}

// SnapshotItems returns a page of the last persisted shared members. It does
// not evaluate personal rules, refresh sources, or build a missing snapshot.
func (s *Service) SnapshotItems(ctx context.Context, key core.RatingKey, offset, limit int) (core.Page, error) {
	row, err := s.rowByKey(ctx, key)
	if err != nil {
		return core.Page{}, err
	}
	if row.lastBuilt.IsZero() || row.buildHash == "" {
		return core.Page{}, ErrSnapshotNotBuilt
	}
	if offset < 0 {
		offset = 0
	}
	if limit < 1 || limit > 50 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT m.key,m.shared,COALESCE(p.token,'') FROM collections_members m
		LEFT JOIN collections_plugin_members p ON p.spec_id=m.spec_id AND p.pos=m.pos
		WHERE m.spec_id=? AND m.shared=1 ORDER BY m.pos LIMIT ? OFFSET ?`, row.id, limit, offset)
	if err != nil {
		return core.Page{}, err
	}
	var raw []storedMemberRow
	for rows.Next() {
		var k core.RatingKey
		var shared int
		var itemRef string
		if err := rows.Scan(&k, &shared, &itemRef); err != nil {
			rows.Close()
			return core.Page{}, err
		}
		raw = append(raw, storedMemberRow{specID: row.id, key: k, shared: shared, itemRef: itemRef})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return core.Page{}, err
	}
	resolved, err := s.resolveStoredMemberRows(ctx, raw)
	if err != nil {
		return core.Page{}, err
	}
	keys := make([]core.RatingKey, 0, len(resolved))
	for _, r := range resolved {
		keys = append(keys, r.key)
	}
	includeFuture := row.spec.ReleaseMode == "upcoming" || row.spec.ReleaseMode == "mixed"
	items, err := s.snapshotMemberTitles(ctx, keys, includeFuture)
	if err != nil {
		return core.Page{}, err
	}
	return core.Page{Items: items, Total: row.itemCount}, nil
}
