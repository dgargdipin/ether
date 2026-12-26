package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

type showOrderRow struct {
	showOrder
	hasOverride bool
}

type requestShowOrderRows struct {
	mu    sync.Mutex
	byKey map[core.RatingKey]showOrderRow
}

// Keep stored facts from each batch available to the other readers of the
// request. A preload or browse can read the same shows as a later point lookup
// under a different viewer or discovery context. Library defaults are still
// resolved under the caller's context by queryShowOrders.
func (c *Catalog) readShowOrderRows(ctx context.Context, gen uint64, keys []core.RatingKey) ([]showOrderRow, error) {
	db := c.metadataReader(ctx)
	var cached map[core.RatingKey]showOrderRow
	missing := keys
	if reqmemo.Active(ctx) && ctx.Value(resolvingEpisodeDefault{}) == nil {
		memoKey := fmt.Sprintf("catalog:show-order-rows:%p:%p:%d", c, db, gen)
		memo, err := reqmemo.Do(ctx, memoKey, func() (*requestShowOrderRows, error) {
			return &requestShowOrderRows{byKey: make(map[core.RatingKey]showOrderRow)}, nil
		})
		if err != nil {
			return nil, err
		}
		memo.mu.Lock()
		defer memo.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cached = memo.byKey
		missing = nil
		for _, key := range keys {
			if _, ok := cached[key]; !ok {
				missing = append(missing, key)
			}
		}
	}
	var loaded map[core.RatingKey]showOrderRow
	if len(missing) > 0 {
		var err error
		loaded, err = c.queryShowOrderRows(ctx, db, missing)
		if err != nil {
			return nil, err
		}
		if cached != nil && c.writeGen.Load() == gen {
			for _, key := range missing {
				if len(cached) >= 4096 {
					break
				}
				cached[key] = loaded[key]
			}
		}
	}
	out := make([]showOrderRow, 0, len(keys))
	for _, key := range keys {
		row, ok := cached[key]
		if ok {
			row.title = cloneTitle(row.title)
		} else {
			row = loaded[key]
		}
		if row.title.Key != 0 {
			out = append(out, row)
		}
	}
	return out, nil
}

func (c *Catalog) queryShowOrderRows(ctx context.Context, db *sql.DB, keys []core.RatingKey) (map[core.RatingKey]showOrderRow, error) {
	filter, args := c.keyMembership("t.key", false, keys)
	rows, err := store.QueryRead(ctx, db, `SELECT `+prefixedCols("t")+`,COALESCE(o.provider,''),COALESCE(o.order_kind,''),o.show_key IS NOT NULL
 FROM catalog_titles t LEFT JOIN catalog_episode_order o ON o.show_key=t.key WHERE t.type='show' AND `+filter, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[core.RatingKey]showOrderRow, len(keys))
	for rows.Next() {
		var row showOrderRow
		st, err := scanTitle(extraScan{rows, []any{&row.order.Source, &row.order.Kind, &row.hasOverride}})
		if err != nil {
			return nil, err
		}
		row.title = st.t
		out[row.title.Key] = row
	}
	return out, rows.Err()
}
