package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
)

func TestStatementCacheBoundAndHotSurvivesOneOffQueries(t *testing.T) {
	probe, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	inner, err := probe.Driver().Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	c := &stmtConn{sqliteConn: &sqliteConn{inner: inner, free: map[string][]driver.Stmt{}}}
	defer c.Close()
	hot := "SELECT 42"
	for i := 0; i < 10; i++ {
		s, err := c.Prepare(hot)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
	for i := 0; i < stmtCacheEntries*3; i++ {
		s, err := c.Prepare(fmt.Sprintf("SELECT %d", 1000+i))
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
	if len(c.free[hot]) == 0 {
		t.Fatal("hot statement evicted by one-off queries")
	}
	entries, overhead := 0, 0
	for q, list := range c.free {
		entries += len(list)
		overhead += len(list) * (2*len(q) + 512)
	}
	bytes, _, err := inner.(sqlite.DBStatus).Status(sqlite.DBStatusStmtUsed, false)
	if err != nil {
		t.Fatal(err)
	}
	if entries > stmtCacheEntries || bytes+overhead > stmtCacheBytes {
		t.Fatalf("cache entries=%d bytes=%d", entries, bytes+overhead)
	}
	t.Logf("retained entries=%d SQLite statement bytes=%d accounting overhead=%d", entries, bytes, overhead)
	oversized := "SELECT '" + strings.Repeat("x", stmtCacheBytes) + "'"
	s, err := c.Prepare(oversized)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if len(c.free[oversized]) != 0 {
		t.Fatal("oversized statement cached")
	}
}

func TestStatementCacheAdmitsReturningStatementAtCapacity(t *testing.T) {
	probe, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	inner, err := probe.Driver().Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	c := &stmtConn{sqliteConn: &sqliteConn{inner: inner, free: map[string][]driver.Stmt{}}}
	defer c.Close()

	prepareAndRelease := func(query string) {
		t.Helper()
		stmt, err := c.Prepare(query)
		if err != nil {
			t.Fatal(err)
		}
		if err := stmt.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// Give each incumbent a hit. A policy that always evicts the least
	// popular statement would immediately discard any new statement here.
	for i := range stmtCacheEntries {
		query := fmt.Sprintf("SELECT %d", i)
		prepareAndRelease(query)
		prepareAndRelease(query)
	}
	if c.freeEntries != stmtCacheEntries {
		t.Fatalf("cache has %d statements before the probe, want %d", c.freeEntries, stmtCacheEntries)
	}
	const newQuery = "SELECT 10000"
	prepareAndRelease(newQuery)
	stmt, err := c.Prepare(newQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	if !stmt.(stmtHold).reused {
		t.Fatal("the newly returned statement was not admitted")
	}
}

func TestStatementCacheReservationsAreProcessBounded(t *testing.T) {
	probe, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	var conns []*stmtConn
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
	})
	stmtReservations.Lock()
	baseline := stmtReservations.count
	stmtReservations.Unlock()
	for i := 0; i < stmtCacheConnections+1; i++ {
		inner, err := probe.Driver().Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		c := &stmtConn{sqliteConn: &sqliteConn{inner: inner, free: map[string][]driver.Stmt{}}}
		conns = append(conns, c)
		s, err := c.Prepare("SELECT 1")
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
	stmtReservations.Lock()
	got := stmtReservations.count
	stmtReservations.Unlock()
	if got > stmtCacheConnections {
		t.Fatalf("reservations %d exceed %d", got, stmtCacheConnections)
	}
	if baseline == 0 && len(conns[len(conns)-1].free) != 0 {
		t.Fatal("connection beyond budget cached a statement")
	}
}

func TestCachedSQLiteStatementsReuse(t *testing.T) {
	db, err := sql.Open("sqlite-cached", "file::memory:?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE sample(id INTEGER PRIMARY KEY, name TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO sample(name) VALUES(?)`, "one"); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		t.Helper()
		var name string
		if err := db.QueryRowContext(ctx, `SELECT name FROM sample WHERE id=?`, 1).Scan(&name); err != nil {
			t.Fatal(err)
		}
		return name
	}
	first := read()
	if first != "one" || read() != "one" {
		t.Fatal(read())
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sample SET name=? WHERE id=?`, "two", 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if read() != "two" {
		t.Fatal(read())
	}
}

// Keep each reader open until all four connections have entered the query.
// This checks overlap directly, independent of scheduler speed or disk latency.
func TestCachedStatementsDoNotSerializeReaders(t *testing.T) {
	db, err := sql.Open("sqlite-cached", filepath.Join(t.TempDir(), "browse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(4)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ready := make(chan error, 4)
	release := make(chan struct{})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(release)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows, err := db.QueryContext(ctx, "SELECT 42 UNION ALL SELECT 43")
			if err != nil {
				ready <- err
				return
			}
			defer rows.Close()
			if !rows.Next() {
				ready <- fmt.Errorf("first row missing: %v", rows.Err())
				return
			}
			var value int
			if err := rows.Scan(&value); err != nil {
				ready <- err
				return
			}
			if value != 42 {
				ready <- fmt.Errorf("first row = %d", value)
				return
			}
			ready <- nil
			<-release
		}()
	}
	for range 4 {
		select {
		case err := <-ready:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("cached readers could not overlap:", ctx.Err())
		}
	}
}

func BenchmarkCachedBrowseRead(b *testing.B) {
	db, err := sql.Open("sqlite-cached", filepath.Join(b.TempDir(), "browse.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(4)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE sample(id INTEGER PRIMARY KEY, name TEXT)`); err != nil {
		b.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO sample(name) VALUES(?)`, "one"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			var name string
			if err := db.QueryRowContext(ctx, `SELECT name FROM sample WHERE id=?`, 1).Scan(&name); err != nil {
				b.Fatal(err)
			}
		}
	})
}
