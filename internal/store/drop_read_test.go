package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// The reading before a drop must be of the very index that is dropped: SQLite
// answers a COUNT(*) from the table's smallest index.
func TestReadObjectReadsTheIndexItNames(t *testing.T) {
	ctx := context.Background()
	db := openSQLitePool(sqliteFileURI(filepath.Join(t.TempDir(), "x.db"))+"?mode=rwc&_txlock=immediate", 1, false)
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT, b TEXT, kind TEXT);
CREATE INDEX t_small ON t(id);
CREATE INDEX t_whole ON t(lower(a), b);
CREATE INDEX "t (odd" ON "t"(a, b) WHERE kind='x) (' AND (b<>'' OR a<>'');
CREATE UNIQUE INDEX t_partial ON t(id, a)
 WHERE kind<>'';
INSERT INTO t WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<500) SELECT i,'a'||i,'b'||i,CASE i%2 WHEN 0 THEN 'x) (' ELSE 'y' END FROM n`); err != nil {
		t.Fatal(err)
	}
	for _, index := range []string{"t_small", "t_whole", "t (odd", "t_partial"} {
		o := droppedObject{table: "t", index: index}
		read, err := objectRead(ctx, db, o)
		if err != nil {
			t.Fatalf("%s: %v", index, err)
		}
		var a, b, c int
		var plan string
		if err := db.QueryRowContext(ctx, "EXPLAIN QUERY PLAN "+read).Scan(&a, &b, &c, &plan); err != nil {
			t.Fatalf("%s: %s: %v", index, read, err)
		}
		if !strings.HasSuffix(plan, " INDEX "+index) {
			t.Errorf("%s: %s reads: %s", index, read, plan)
		}
		if err := readObject(ctx, db, o); err != nil {
			t.Errorf("%s: %v", index, err)
		}
	}
	if err := readObject(ctx, db, droppedObject{table: "t"}); err != nil {
		t.Error(err)
	}
	// SQLite drops the indexes of a table's constraints with the table.
	if _, err := db.ExecContext(ctx, `CREATE TABLE k(a TEXT, b TEXT UNIQUE, PRIMARY KEY(a,b)); CREATE INDEX k_b ON k(b);
CREATE TABLE w(a TEXT, b TEXT UNIQUE, PRIMARY KEY(a,b)) WITHOUT ROWID`); err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]int{"k": 2, "w": 1, "t": 0} {
		keys, err := keyIndexes(ctx, db, table)
		if err != nil || len(keys) != want {
			t.Errorf("%s: key indexes %v, want %d: %v", table, keys, want, err)
		}
		for _, key := range keys {
			if read, err := objectRead(ctx, db, droppedObject{table: table, index: key}); err != nil {
				t.Error(err)
			} else if _, err := db.ExecContext(ctx, read); err != nil {
				t.Errorf("%s: %v", key, err)
			}
		}
	}
}
