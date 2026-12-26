package store

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Clients write without pause while the upgrade builds its indexes. Beta 8
// cancelled an index build for every queued foreground writer and never
// finished one on a large catalogue. Every build is now one turn that nothing
// interrupts, so every index and every step that waits for one is finished,
// and no build is ever cancelled.
func TestOnlineIndexBuildsFinishUnderSteadyForegroundWrites(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	const bigRows = 25_000 // above analyzeCopyRows: read first, admitted while no client writes wait
	if bigRows <= analyzeCopyRows {
		t.Fatalf("the large table has %d rows, not more than %d", bigRows, analyzeCopyRows)
	}
	Register("onlinestream", 1, `
		CREATE TABLE onlinestream_titles(id INTEGER PRIMARY KEY, kind TEXT NOT NULL, rank INTEGER NOT NULL, label TEXT NOT NULL);
		CREATE TABLE onlinestream_small(id INTEGER PRIMARY KEY, name TEXT NOT NULL);
		CREATE TABLE onlinestream_plays(id INTEGER PRIMARY KEY, title INTEGER NOT NULL);`)
	path := releasedDatabase(t, `
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<25000)
		INSERT INTO onlinestream_titles(id,kind,rank,label) SELECT i, CASE i%3 WHEN 0 THEN 'movie' WHEN 1 THEN 'show' ELSE 'episode' END, i%97, 'title '||i FROM n;
		INSERT INTO onlinestream_small(id,name) VALUES (1,'one'),(2,'two'),(3,'three');`)
	// An index-only migration on the large table, one on a small table, a
	// backfill that asks for an index on the large table before it writes,
	// and a migration held behind that backfill.
	Register("onlinestream", 2, `
		CREATE INDEX onlinestream_kind_rank ON onlinestream_titles(kind, rank);
		CREATE INDEX onlinestream_ranked ON onlinestream_titles(rank, label) WHERE rank>50;`)
	Register("onlinestreamsmall", 1, `CREATE INDEX onlinestream_small_name ON onlinestream_small(name);`)
	Register("onlinestreamfill", 1, "")
	RegisterSQLiteChunks("onlinestreamfill", 1, func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			_, err := tx.ExecContext(ctx, `CREATE TABLE onlinestream_marks(id INTEGER PRIMARY KEY)`)
			return "0", false, err
		}
		if err := BuildSQLiteMigrationIndex(ctx, tx, SQLiteIndex{
			Name: "onlinestream_label", DDL: `CREATE INDEX onlinestream_label ON onlinestream_titles(label)`,
		}); err != nil {
			return "", false, err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO onlinestream_marks(id) SELECT id FROM onlinestream_titles INDEXED BY onlinestream_label WHERE label='title 7'`)
		return "", err == nil, err
	})
	Register("onlinestreamfill", 2, `CREATE TABLE onlinestream_after(note TEXT NOT NULL);`)

	db := mustOpenOnline(t, path)
	status := OnlineUpgrade(ctx, db)
	if status.Steps != 4 || status.Done != 0 {
		t.Fatalf("after the open the upgrade is %+v, want every step left for after listening", status)
	}
	steps := status.Steps

	// A client writes, one write after another, for as long as the upgrade
	// runs.
	stop := make(chan struct{})
	var writes atomic.Int64
	var writer sync.WaitGroup
	var writeErr atomic.Pointer[error]
	first := make(chan struct{})
	writer.Add(1)
	go func() {
		defer writer.Done()
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO onlinestream_plays(title) VALUES(?)`, i%bigRows+1); err != nil {
				writeErr.Store(&err)
				return
			}
			if writes.Add(1) == 1 {
				close(first)
			}
		}
	}()
	<-first

	// The server's queue runs the upgrade. The deadline only stops a test
	// that would otherwise hang; nothing is measured against it.
	serve, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	served := make(chan struct{})
	go func() {
		defer close(served)
		ServeOnlineWork(serve, db, func(key string, err error) {
			if serve.Err() == nil {
				t.Errorf("online work %s failed: %v", key, err)
			}
		})
	}()
	for OnlineUpgrade(ctx, db).Pending() && serve.Err() == nil {
		if err := DrainOnlineWork(serve, db); err != nil && serve.Err() == nil {
			t.Fatalf("drain: %v", err)
		}
	}
	during := writes.Load()
	close(stop)
	writer.Wait()
	cancel()
	<-served

	if p := writeErr.Load(); p != nil {
		t.Fatalf("a client write failed during the upgrade: %v", *p)
	}
	if during < 2 {
		t.Errorf("the client wrote %d times during the upgrade; the test did not contend", during)
	}
	status = OnlineUpgrade(ctx, db)
	if status.Pending() || status.Done != steps || status.Steps != steps || len(status.Failed) != 0 {
		t.Fatalf("the upgrade under client writes ended at %+v, want %d of %d steps done", status, steps, steps)
	}
	for _, m := range []struct {
		component string
		version   int
	}{{"onlinestream", 2}, {"onlinestreamsmall", 1}, {"onlinestreamfill", 1}, {"onlinestreamfill", 2}} {
		wantApplied(t, db, m.component, m.version, true)
	}
	for _, name := range []string{"onlinestream_kind_rank", "onlinestream_ranked", "onlinestream_small_name", "onlinestream_label"} {
		if indexSQL(t, db, name) == "" {
			t.Errorf("%s was not built", name)
		}
		// Each index committed with its statistics.
		if onlineCount(t, db, `SELECT COUNT(*) FROM sqlite_stat1 WHERE idx=?`, name) != 1 {
			t.Errorf("%s has no statistics", name)
		}
	}
	if got := onlineCount(t, db, `SELECT COUNT(*) FROM onlinestream_marks`); got != 1 {
		t.Errorf("the backfill that waited for its index wrote %d rows, want 1", got)
	}
	builds := OnlineIndexBuilds(ctx, db)
	if builds.Built != 4 || builds.Interrupted != 0 {
		t.Errorf("the upgrade built %d indexes with %d builds interrupted, want 4 and none", builds.Built, builds.Interrupted)
	}
}

// The beta 8 livelock (#1717 report on a 3.85 GB library): an idle poller
// opened an empty write transaction every second (the flows runtime's
// ClaimDueRuns with no runs), and each one cancelled the online index build
// on 1.45M rows. Here such a poller opens one empty write transaction after
// another, with no pause at all, which is harder than once a second: the
// build still runs to its commit, uninterrupted, and the poller keeps going.
func TestOnlineIndexBuildFinishesUnderEmptyPollerTransactions(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	const rows = 25_000 // above analyzeCopyRows: read first, then one turn while no client writer waits
	if rows <= analyzeCopyRows {
		t.Fatalf("the table has %d rows, not more than %d", rows, analyzeCopyRows)
	}
	Register("onlinepoll", 1, `CREATE TABLE onlinepoll_credits(id INTEGER PRIMARY KEY, person INTEGER NOT NULL, rank INTEGER NOT NULL);`)
	path := releasedDatabase(t, `
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<25000)
		INSERT INTO onlinepoll_credits(id,person,rank) SELECT i, i%911, i%97 FROM n;`)
	Register("onlinepoll", 2, `CREATE INDEX onlinepoll_person_rank ON onlinepoll_credits(person, rank);`)

	db := mustOpenOnline(t, path)
	if status := OnlineUpgrade(ctx, db); status.Steps != 1 || status.Done != 0 {
		t.Fatalf("after the open the upgrade is %+v, want the index left for after listening", status)
	}

	stop := make(chan struct{})
	var polls atomic.Int64
	var pollErr atomic.Pointer[error]
	first := make(chan struct{})
	var poller sync.WaitGroup
	poller.Add(1)
	go func() {
		defer poller.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			// A foreground write transaction that finds nothing to do.
			err := func() error {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer tx.Rollback()
				var n int
				return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM onlinepoll_credits WHERE id<0`).Scan(&n)
			}()
			if err != nil {
				pollErr.Store(&err)
				return
			}
			if polls.Add(1) == 1 {
				close(first)
			}
		}
	}()
	<-first

	// The deadline only stops a test that would otherwise hang.
	serve, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	served := make(chan struct{})
	go func() {
		defer close(served)
		ServeOnlineWork(serve, db, func(key string, err error) {
			if serve.Err() == nil {
				t.Errorf("online work %s failed: %v", key, err)
			}
		})
	}()
	for OnlineUpgrade(ctx, db).Pending() && serve.Err() == nil {
		if err := DrainOnlineWork(serve, db); err != nil && serve.Err() == nil {
			t.Fatalf("drain: %v", err)
		}
	}
	during := polls.Load()
	close(stop)
	poller.Wait()
	cancel()
	<-served

	if p := pollErr.Load(); p != nil {
		t.Fatalf("a poller transaction failed during the build: %v", *p)
	}
	if during < 2 {
		t.Errorf("the poller ran %d transactions during the build; the test did not contend", during)
	}
	if status := OnlineUpgrade(ctx, db); status.Pending() || len(status.Failed) != 0 {
		t.Fatalf("the upgrade under the poller ended at %+v", status)
	}
	wantApplied(t, db, "onlinepoll", 2, true)
	if indexSQL(t, db, "onlinepoll_person_rank") == "" {
		t.Fatal("the index was not built")
	}
	if builds := OnlineIndexBuilds(ctx, db); builds.Built != 1 || builds.Interrupted != 0 {
		t.Errorf("built %d indexes with %d builds interrupted, want 1 and none", builds.Built, builds.Interrupted)
	}
}
