package store

import (
	"context"
	"database/sql"
	"testing"

	"modernc.org/libc"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestSQLiteRuntimeTuning(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite-cached", "file::memory:?cache=private")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	before := sqlitePageCache.Stats()
	db.SetMaxOpenConns(2)
	for range 2 {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, "CREATE TABLE runtime_probe (n INTEGER PRIMARY KEY)"); err != nil {
			t.Fatalf("initialize private connection: %v", err)
		}
		if err := conn.Raw(func(dc any) error {
			_, hits, err := dc.(*stmtConn).inner.(sqlite.DBStatus).Status(sqlite.DBStatusLookasideHit, false)
			if err == nil && hits == 0 {
				t.Error("SQLite connection never used its lookaside buffer")
			}
			return err
		}); err != nil {
			t.Fatalf("inspect SQLite lookaside: %v", err)
		}
	}
	after := sqlitePageCache.Stats()
	if after.Caches-before.Caches < 2 || after.Allocs == before.Allocs {
		t.Errorf("private connections did not use separate page caches: before %+v, after %+v", before, after)
	}

	tls := libc.NewTLS()
	defer tls.Close()
	if used := sqlite3.Xsqlite3_memory_used(tls); used != 0 {
		t.Errorf("SQLite memory status recorded %d bytes with MEMSTATUS disabled", used)
	}
}
