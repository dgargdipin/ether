package networkindex

import (
	"context"
	"database/sql"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/store"
)

// Online backfills of the network index.
//
// network_index/1 and each network_index_links_<scope>/1 install their
// tables and the triggers that keep them current, and nothing that reads the
// library: filling them is proportional to the catalogue, so it runs after
// the server listens, in chunks (store.RegisterBackfill). The member
// triggers maintain everything derived from a member row (counts, facets,
// saved keywords, rule facts, the presence epoch), so a chunk only inserts
// the member and link rows its range is missing. Rows a trigger wrote first
// are current and are kept.
//
// Until every backfill is done the index is incomplete, and Ready says so:
// readers show what v0.4.1 showed, no network rows.

const (
	membersBackfill = "network_index_members_backfill"
	// backfillTitles is the most catalogue titles one member chunk covers.
	backfillTitles = 2000
	// backfillLinks is the most membership rows one link chunk covers.
	backfillLinks = 2000
)

var backfills = struct {
	sync.Mutex
	components []string
}{components: []string{membersBackfill}}

func init() {
	store.RegisterBackfill(membersBackfill, "network_index", 1, memberChunk(store.SQLite), memberChunk(store.Postgres))
}

// Ready reports whether every network index backfill is complete.
func Ready(ctx context.Context, db *sql.DB) bool {
	backfills.Lock()
	components := append([]string(nil), backfills.components...)
	backfills.Unlock()
	ready, err := store.AllApplied(ctx, db, 1, components...)
	return err == nil && ready
}

// memberChunk inserts the member rows of the next range of catalogue keys.
func memberChunk(d store.Dialect) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		r, err := store.NextKeyRange(ctx, tx, "catalog_titles", "t", "key", cursor, backfillTitles)
		if err != nil {
			return "", false, err
		}
		if d == store.Postgres {
			// The member triggers lock a show's title row before they write
			// its members. Hold the range's rows the same way, so no write
			// slips between what this chunk reads and what it inserts.
			if _, err := tx.ExecContext(ctx, "SELECT 1 FROM catalog_titles t WHERE "+r.Where+
				" AND t.type='show' ORDER BY t.key FOR SHARE", r.Args...); err != nil {
				return "", false, err
			}
		}
		if _, err := tx.ExecContext(ctx, projection+memberRowsMatching(studioJoin, r.Where, "")+memberIgnore,
			append(append(append([]any(nil), r.Args...), r.Args...), r.Args...)...); err != nil {
			return "", false, err
		}
		return r.Next, r.Last, nil
	}
}

// registerScopeBackfill registers the backfill of the links of one scope,
// which reads table m in the order of its primary key, order. insert reads
// the rows of m that match $range.
func registerScopeBackfill(component, name, table, order, insert string) {
	backfills.Lock()
	backfills.components = append(backfills.components, component)
	backfills.Unlock()
	chunk := func(d store.Dialect) store.BackfillChunk {
		return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			r, err := store.NextKeyRange(ctx, tx, table, "m", order, cursor, backfillLinks)
			if err != nil {
				return "", false, err
			}
			if d == store.Postgres {
				// The scope's triggers write a link when its row changes.
				// Hold the range's rows so none changes between what this
				// chunk reads and what it inserts.
				if _, err := tx.ExecContext(ctx, "SELECT 1 FROM "+table+" m WHERE "+r.Where+" ORDER BY "+order+" FOR SHARE", r.Args...); err != nil {
					return "", false, err
				}
			}
			if _, err := tx.ExecContext(ctx, strings.Replace(insert, "$range", r.Where, 1), r.Args...); err != nil {
				return "", false, err
			}
			return r.Next, r.Last, nil
		}
	}
	store.RegisterBackfill(component, name, 1, chunk(store.SQLite), chunk(store.Postgres))
}
