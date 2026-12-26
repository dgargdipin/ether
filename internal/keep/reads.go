package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func sighting(status RouteStatus) bool {
	return status == RoutePresent || status == RoutePending || status == RouteCached
}

// PutRoute records positive evidence, including from presence-only lists.
// Only a complete account read can advance the generation or count a miss.
func (s *Store) PutRoute(ctx context.Context, r Route) error {
	return s.putRoute(ctx, r, nil)
}

// Only a settlement that proved creation supplies a claim. A later sighting
// never replaces it or fills one in for an existing route.
func (s *Store) putRoute(ctx context.Context, r Route, claimID *string) error {
	if r.AccountFP == "" || r.ProviderID == "" || !sighting(r.Status) || r.Origin != OriginAdded && r.Origin != OriginMatched && r.Origin != OriginServed {
		return fmt.Errorf("keep: invalid route")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		h, err := scanHold(tx.QueryRowContext(ctx, `UPDATE keep_holds SET name=name WHERE id=? RETURNING `+holdColumns, r.HoldID))
		if err != nil {
			return err
		}
		if _, err = rememberSelections(ctx, tx, h, []Selection{r.Selection}); err != nil {
			return err
		}
		selection, err := json.Marshal(r.Selection)
		if err != nil {
			return err
		}
		now, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,selection,origin,status,seen_at,updated_at,claim_id) VALUES(?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(hold_id,provider_id,account_fp,item_id) DO UPDATE SET
 origin=CASE WHEN keep_routes.origin='matched' THEN keep_routes.origin ELSE excluded.origin END,
 selection=CASE WHEN excluded.selection='{}' THEN keep_routes.selection ELSE excluded.selection END,
 status=excluded.status,misses=0,seen_at=excluded.seen_at,updated_at=excluded.updated_at`, r.HoldID, r.ProviderID, r.AccountFP, r.ItemID, string(selection), r.Origin, r.Status, ms(r.SeenAt), ms(now), claimID)
		return err
	})
}

// ReadStart captures the generation and database time before fetching an inventory.
type ReadStart struct {
	provider, fp string
	generation   int64
	at           time.Time
}

func (s *Store) StartRead(ctx context.Context, provider, fp string) (ReadStart, error) {
	if provider == "" || fp == "" {
		return ReadStart{}, fmt.Errorf("keep: missing account")
	}
	a, err := s.AccountRead(ctx, provider, fp)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return ReadStart{}, err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return ReadStart{}, err
	}
	return ReadStart{provider, fp, a.Generation, at}, nil
}

// CompleteRead applies a complete inventory once. Itemless services never miss.
func (s *Store) CompleteRead(ctx context.Context, a ReadStart, items map[string]RouteStatus) error {
	if a.at.IsZero() {
		return fmt.Errorf("keep: missing read start")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		completed, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		now := ms(completed)
		if _, err := tx.ExecContext(ctx, `INSERT INTO keep_account_reads(provider_id,account_fp,updated_at) VALUES(?,?,?) ON CONFLICT DO NOTHING`, a.provider, a.fp, now); err != nil {
			return err
		}
		if err := changed(tx.ExecContext(ctx, `UPDATE keep_account_reads SET generation=generation+1,previous_complete_at=complete_at,complete_at=?,attempted_at=?,items=?,updated_at=? WHERE provider_id=? AND account_fp=? AND generation=?`, now, ms(a.at), len(items), now, a.provider, a.fp, a.generation)); err != nil {
			return err
		}
		for id, status := range items {
			if id == "" || !sighting(status) {
				return fmt.Errorf("keep: invalid sighting")
			}
		}
		// Work scales with tracked items even for a large account inventory.
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT item_id FROM keep_routes WHERE provider_id=? AND account_fp=? AND item_id<>'' ORDER BY item_id`, a.provider, a.fp)
		if err != nil {
			return err
		}
		defer rows.Close()
		seen := make(map[RouteStatus][]string)
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			if status, ok := items[id]; ok {
				seen[status] = append(seen[status], id)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// Keep each write below both engines' parameter limits. A sighting
		// that arrived during the read is newer than either kind of result.
		for _, status := range []RouteStatus{RoutePresent, RouteCached, RoutePending} {
			for batch := range store.Chunks(seen[status], 500) {
				args := []any{status, a.generation + 1, now, now, a.provider, a.fp, ms(a.at)}
				for _, id := range batch {
					args = append(args, id)
				}
				if _, err := tx.ExecContext(ctx, `UPDATE keep_routes SET status=?,misses=0,seen_generation=?,seen_at=?,updated_at=?
WHERE provider_id=? AND account_fp=? AND updated_at<? AND item_id IN (`+store.Placeholders(len(batch))+`)`, args...); err != nil {
					return err
				}
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE keep_routes SET misses=misses+1,status=CASE WHEN misses>=1 THEN 'gone' ELSE status END,updated_at=?
WHERE provider_id=? AND account_fp=? AND item_id<>'' AND updated_at<? AND seen_generation<? AND status<>'gone'`, now, a.provider, a.fp, ms(a.at), a.generation+1)
		return err
	})
}
