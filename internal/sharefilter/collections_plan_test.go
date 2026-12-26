package sharefilter

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
	_ "modernc.org/sqlite"
)

// A restricted listing probes owner collection labels once per row. On
// SQLite the labelled members must be one uncorrelated list per statement,
// never a per-row join that parses spec_json or scans collections_members,
// and must match exactly what the keyed EXISTS join matched.
func TestOwnerCollectionMatchSQLiteListOncePerStatement(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, statement := range []string{
		`CREATE TABLE collections_specs (id INTEGER PRIMARY KEY, builtin INTEGER NOT NULL DEFAULT 0, owner_user_id INTEGER NOT NULL DEFAULT 0, spec_json TEXT NOT NULL)`,
		`CREATE TABLE collections_members (spec_id INTEGER NOT NULL, pos INTEGER NOT NULL, key INTEGER NOT NULL, shared INTEGER NOT NULL DEFAULT 1, PRIMARY KEY (spec_id, pos))`,
		`CREATE INDEX collections_members_title ON collections_members(key)`,
		`CREATE INDEX collections_members_profile_lookup ON collections_members(spec_id,key,shared)`,
		`CREATE TABLE titles (key INTEGER)`,
		`INSERT INTO collections_specs(id,builtin,owner_user_id,spec_json) VALUES
			(1,0,0,'{"name":" Hidden "}'),(2,0,7,'{"name":"Hidden"}'),(3,1,0,'{"name":"Hidden"}'),(4,0,0,'{"name":"Other"}')`,
		`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES
			(1,0,10,1),(1,1,11,0),(2,0,12,1),(3,0,13,1),(4,0,14,1),(1,2,15,1),(4,1,15,1)`,
		`INSERT INTO titles(key) VALUES (10),(11),(12),(13),(14),(15),(16),(NULL)`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	labels := []string{"hidden"}
	pred, args := OwnerCollectionMatchSQL(store.SQLite, "titles.key", labels)
	match, matchArgs := collectionMatchSQL(store.SQLite, "json_extract(cs.spec_json, '$.name')", labels)
	keyed := `EXISTS (SELECT 1 FROM collections_members cm JOIN collections_specs cs ON cs.id=cm.spec_id
		WHERE cm.key=titles.key AND cm.shared=1 AND cs.owner_user_id=0 AND cs.builtin=0 AND ` + match + ` LIMIT 1 OFFSET 0)`
	query := "SELECT titles.key, " + pred + ", NOT " + pred + ", " + keyed + " FROM titles ORDER BY titles.key"
	bind := append(append(append([]any(nil), args...), args...), matchArgs...)
	rows, err := db.QueryContext(ctx, query, bind...)
	if err != nil {
		t.Fatal(err)
	}
	matched := map[int64]bool{}
	for rows.Next() {
		var key sql.NullInt64
		var got, negated, want bool
		if err := rows.Scan(&key, &got, &negated, &want); err != nil {
			t.Fatal(err)
		}
		if got != want || negated == got {
			t.Errorf("key %v: list match %v (NOT %v), keyed EXISTS %v", key, got, negated, want)
		}
		if got {
			matched[key.Int64] = true
		}
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(matched) != 2 || !matched[10] || !matched[15] {
		t.Fatalf("owner collection label matched %v, want keys 10 and 15", matched)
	}

	plan := explainPlan(t, ctx, db, "SELECT titles.key FROM titles WHERE NOT "+pred, args...)
	if !strings.Contains(plan, "LIST SUBQUERY") || strings.Contains(plan, "CORRELATED") {
		t.Fatalf("owner collection labels must be one uncorrelated list per statement, got:\n%s", plan)
	}

	// The page-bounded probe matches the same keys, seeking by member key
	// and checking each matching membership's spec by primary key.
	probe, probeArgs := OwnerCollectionProbeSQL(store.SQLite, "titles.key", labels)
	rows, err = db.QueryContext(ctx, "SELECT titles.key, "+probe+", "+pred+" FROM titles ORDER BY titles.key", append(append([]any(nil), probeArgs...), args...)...)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var key sql.NullInt64
		var got, want bool
		if err := rows.Scan(&key, &got, &want); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("key %v: probe %v, list match %v", key, got, want)
		}
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	plan = explainPlan(t, ctx, db, "SELECT titles.key FROM titles WHERE "+probe, probeArgs...)
	if !strings.Contains(plan, "USING INDEX collections_members_title (key=?)") ||
		!strings.Contains(plan, "SEARCH cs USING INTEGER PRIMARY KEY (rowid=?)") || strings.Contains(plan, "LIST SUBQUERY") {
		t.Fatalf("owner collection probe must seek by member key and spec primary key, got:\n%s", plan)
	}
}

func explainPlan(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v\n%s", err, query)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}
