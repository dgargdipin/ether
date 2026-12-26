package experience

import (
	"context"
	"database/sql"
	"fmt"
	"sort"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

const rowVisitBookkeeping = "experience 1 row visit"

type rowVisitScope struct {
	viewer   int64
	device   string
	protocol string
}

func visitScope(req frontend.RowViewRequest) rowVisitScope {
	return rowVisitScope{req.Viewer.ID, req.Device.ID, string(req.Protocol)}
}

type storedVisit struct {
	ref     manifestRow
	expires int64
	payload string
}

type rowVisitWrite struct {
	scope         rowVisitScope
	manifestScope string
	manifest      storedVisit
	rows          map[string]storedVisit // by row scope hash
	retired       map[string]bool        // by snapshot
}

type rowVisitQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type rowVisitStatement struct {
	query string
	args  []any
}

func (s *RowViewService) queueVisit(visit *rowVisitWrite, now int64, statements []rowVisitStatement) error {
	s.visitSequence++
	key := store.BookkeepingKey{Kind: rowVisitBookkeeping, ID: fmt.Sprintf("%020d", s.visitSequence)}
	if !store.QueueBookkeeping(s.o.DB, key, store.BookkeepingWrite{
		ObservedAt: now, Value: visit,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			for _, stmt := range statements {
				if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
					return err
				}
			}
			return nil
		},
	}) {
		return frontend.ErrNotAvailable
	}
	return nil
}

func (s *RowViewService) pendingVisits(scope rowVisitScope) []*rowVisitWrite {
	values := store.PendingBookkeepingValues(s.o.DB, rowVisitBookkeeping)
	keys := make([]string, 0, len(values))
	for key, value := range values {
		if value.(*rowVisitWrite).scope == scope {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	out := make([]*rowVisitWrite, 0, len(keys))
	for _, key := range keys {
		out = append(out, values[key].(*rowVisitWrite))
	}
	return out
}

func pendingManifest(visits []*rowVisitWrite, scope string) (storedVisit, bool) {
	for i := len(visits) - 1; i >= 0; i-- {
		if visits[i].manifestScope == scope {
			return visits[i].manifest, true
		}
	}
	return storedVisit{}, false
}

func overlayRowVisits(visits []*rowVisitWrite, rows map[string]storedVisit) {
	for _, visit := range visits {
		for scope, row := range rows {
			if visit.retired[row.ref.Snapshot] {
				row.expires = 0
				rows[scope] = row
			}
		}
		for scope, row := range visit.rows {
			if prior, ok := rows[scope]; ok && prior.ref.Snapshot != row.ref.Snapshot {
				delete(rows, scope)
			}
			rows[scope] = row
		}
	}
}

func (s *RowViewService) loadVisitManifest(ctx context.Context, req frontend.RowViewRequest, scope string, visits []*rowVisitWrite) (storedVisit, error) {
	if manifest, ok := pendingManifest(visits, scope); ok {
		if manifest.ref.Snapshot == "" {
			return storedVisit{}, sql.ErrNoRows
		}
		return manifest, nil
	}
	var m storedVisit
	err := s.o.DB.QueryRowContext(ctx, `SELECT generation,expires,payload FROM experience_row_view_manifests WHERE scope_hash=? AND viewer_id=? AND device_id=? AND protocol=?`,
		scope, req.Viewer.ID, req.Device.ID, string(req.Protocol)).Scan(&m.ref.Snapshot, &m.expires, &m.payload)
	return m, err
}

// pendingVisitSnapshot also reports superseded snapshots that may still be
// present on disk, so an immediate refresh invalidates the old page.
func pendingVisitSnapshot(visits []*rowVisitWrite, snapshot string) (storedVisit, bool) {
	for i := len(visits) - 1; i >= 0; i-- {
		visit := visits[i]
		if visit.retired[snapshot] {
			return storedVisit{}, true
		}
		for _, row := range visit.rows {
			if row.ref.Snapshot == snapshot {
				return row, true
			}
		}
	}
	return storedVisit{}, false
}

// Count the projected live device state when earlier visits are still queued.
// The durable scope is quota-bounded. Overlay by scope so a concurrent commit
// that is also present in pending never counts twice.
func countVisitRecords(ctx context.Context, db rowVisitQueryer, table string, current *rowVisitWrite, pending []*rowVisitWrite, now int64) (int, error) {
	args := []any{current.scope.viewer, current.scope.device, now}
	where := ` WHERE viewer_id=? AND device_id=? AND expires>?`
	if len(pending) == 0 && len(current.retired) == 0 {
		var count int
		err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+where, args...).Scan(&count)
		return count, err
	}
	if table == "experience_row_view_manifests" {
		rows, err := db.QueryContext(ctx, `SELECT scope_hash FROM `+table+where, args...)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		live := map[string]bool{}
		for rows.Next() {
			var scope string
			if err := rows.Scan(&scope); err != nil {
				return 0, err
			}
			live[scope] = true
		}
		for _, visit := range pending {
			if visit.manifest.expires > now {
				live[visit.manifestScope] = true
			} else {
				delete(live, visit.manifestScope)
			}
		}
		return len(live), rows.Err()
	}
	rows, err := db.QueryContext(ctx, `SELECT scope_hash,snapshot,expires FROM `+table+where, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	live := map[string]storedVisit{}
	for rows.Next() {
		var scope string
		var row storedVisit
		if err := rows.Scan(&scope, &row.ref.Snapshot, &row.expires); err != nil {
			return 0, err
		}
		live[scope] = row
	}
	overlayRowVisits(append(append([]*rowVisitWrite(nil), pending...), current), live)
	count := 0
	for _, row := range live {
		if row.expires > now {
			count++
		}
	}
	return count, rows.Err()
}
