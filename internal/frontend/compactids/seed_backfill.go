package compactids

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// SeedSource is one table whose rows name references to seed.
type SeedSource struct {
	// Table is read in the order of Order, its primary key.
	Table, Order string
	// Ref is the reference a row r names; Where keeps the rows that name one.
	Ref, Where string
	// Distinct is the text column Ref is made of, when an index leads with
	// it: the seed then steps from one of its values to the next instead of
	// reading every row. A library has a row per title and genre and a few
	// dozen genres.
	Distinct string
}

// distinctNames selects, as rows of one column s.Distinct, the values that
// follow its first parameter, as many as its second.
func (s SeedSource) distinctNames() string {
	next := "(SELECT MIN(n." + s.Distinct + ") FROM " + s.Table + " n WHERE n." + s.Distinct + ">"
	return "(WITH RECURSIVE names(name) AS (SELECT " + next + "?) UNION ALL SELECT " + next + "names.name) FROM names WHERE names.name IS NOT NULL)" +
		" SELECT name AS " + s.Distinct + " FROM names WHERE name IS NOT NULL LIMIT ?)"
}

// seedRows is the most source rows one seed chunk reads, and seedNames the
// most distinct names.
const (
	seedRows  = 50_000
	seedNames = 5_000
)

// SeedPending is the statement, at the end of a migration's script, that
// starts surface/kind and marks its seed from sources as owed by component,
// registered with RegisterSeedBackfill.
func SeedPending(surface, kind, component string) string {
	return "INSERT INTO frontend_compact_id_counters(surface,kind,last_id) VALUES('" + surface + "','" + kind + "',0)" +
		" ON CONFLICT(surface,kind) DO NOTHING;" + store.BackfillPending(component)
}

// RegisterSeedBackfill seeds surface/kind from sources after the server
// listens, in chunks: the backfill component of the migration
// parent/version. Each chunk allocates the references its rows name that
// have no ID yet, in the order of the reference, as SeedSQL would. Until
// the seed is done, a reference is allocated when it is first published.
func RegisterSeedBackfill(component, parent string, version int, surface, kind string, sources []SeedSource) {
	allocate := AllocateSQL(surface, kind, "$refs")
	split := strings.Index(allocate, ";\nUPDATE ")
	insert, counter := allocate[:split], allocate[split+2:]
	chunk := func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		var at struct {
			Source int    `json:"source"`
			Key    string `json:"key,omitempty"`
		}
		if cursor != "" {
			if err := json.Unmarshal([]byte(cursor), &at); err != nil {
				return "", false, err
			}
		}
		source := sources[at.Source]
		var refs, key string
		var args []any
		var last bool
		if source.Distinct != "" {
			names := source.distinctNames()
			limit := store.ChunkRows(ctx, seedNames)
			args = []any{at.Key, limit}
			var end sql.NullString
			var count int
			if err := tx.QueryRowContext(ctx, "SELECT MAX(r."+source.Distinct+"),COUNT(*) FROM "+names+" r", args...).Scan(&end, &count); err != nil {
				return "", false, err
			}
			key, last = end.String, count < limit
			refs = "SELECT " + source.Ref + " AS ref FROM " + names + " r WHERE " + source.Where
		} else {
			r, err := store.NextKeyRange(ctx, tx, source.Table, "r", source.Order, at.Key, store.ChunkRows(ctx, seedRows))
			if err != nil {
				return "", false, err
			}
			refs = "SELECT " + source.Ref + " AS ref FROM " + source.Table + " r WHERE (" + source.Where + ") AND " + r.Where
			key, args, last = r.Next, r.Args, r.Last
		}
		// Take the namespace's counter first, as every allocator does.
		if _, err := tx.ExecContext(ctx, "UPDATE frontend_compact_id_counters SET last_id=last_id WHERE surface=? AND kind=?", surface, kind); err != nil {
			return "", false, err
		}
		if _, err := tx.ExecContext(ctx, strings.Replace(insert, "$refs", refs, 1), args...); err != nil {
			return "", false, err
		}
		if _, err := tx.ExecContext(ctx, counter); err != nil {
			return "", false, err
		}
		at.Key = key
		if last {
			if at.Source++; at.Source == len(sources) {
				return "", true, nil
			}
			at.Key = ""
		}
		next, err := json.Marshal(at)
		return string(next), false, err
	}
	store.RegisterBackfill(component, parent, version, chunk, chunk)
}
