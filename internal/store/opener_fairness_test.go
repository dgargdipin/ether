package store

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestOpenWaitsForTheCurrentBuildOnly runs a chain of back-to-back holders
// of the index-build session, as a repair pass over several missing indexes
// or RunDeferredPostgresIndexes over several migrations does, each holding
// it for hold with only the reconnect between them, while a node opens the
// database. The open asks for the migration lock without waiting in the
// database, so it has no place in line; its "opener waiting" marker makes
// every builder that takes the session after it arrived hand it back. The
// open so waits for the holder of the moment, never for the whole chain.
//
// The verdict counts the holds that began before the open was done, not
// time; the wait is logged.
func TestOpenWaitsForTheCurrentBuildOnly(t *testing.T) {
	const hold, chain = 400 * time.Millisecond, 15
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db, err := OpenMemoryOwnDatabase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if DialectOf(db) != Postgres {
		t.Skip("PostgreSQL only: SQLite has no index-build session")
	}
	first := make(chan struct{})
	done := make(chan struct{})
	var holds atomic.Int32
	go func() {
		defer close(done)
		for i := 0; i < chain && ctx.Err() == nil; i++ {
			_, _ = tryPostgresIndexBuild(ctx, db, func(*sql.Conn) error {
				if holds.Add(1) == 1 {
					close(first)
				}
				time.Sleep(hold)
				return nil
			})
		}
	}()
	select {
	case <-first:
	case <-done:
		t.Fatal("the chain never took the session")
	}
	start := time.Now()
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	waited := time.Since(start)
	before := holds.Load()
	<-done
	t.Logf("the open waited %v; the chain held the session %d times before it was done (%d in all, of %d, each %v)",
		waited.Round(time.Millisecond), before, holds.Load(), chain, hold)
	// The holder of the moment, and at most one that took the session in
	// the instant before the open's marker was in place.
	if before > 2 {
		t.Fatalf("the open waited for %d holds of the session, not only the one that held it when it arrived", before)
	}
}

// TestOpenThatGivesUpLetsGoOfItsMarker cancels an open while it waits for
// the session: it returns the cancellation, and its "opener waiting" marker
// goes with it, so the next builder takes the session instead of handing
// it back to an open that is no longer there.
func TestOpenThatGivesUpLetsGoOfItsMarker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db, err := OpenMemoryOwnDatabase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if DialectOf(db) != Postgres {
		t.Skip("PostgreSQL only: SQLite has no index-build session")
	}
	held, free, holder := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	defer func() {
		select {
		case <-free:
		default:
			close(free)
		}
	}()
	go func() {
		_, err := tryPostgresIndexBuild(ctx, db, func(*sql.Conn) error {
			close(held)
			<-free
			return nil
		})
		holder <- err
	}()
	<-held
	opening, giveUp := context.WithCancel(ctx)
	defer giveUp()
	opened := make(chan error, 1)
	go func() { opened <- Migrate(opening, db) }()
	for waitingOpenerPID(t, ctx, db) == 0 {
		select {
		case err := <-opened:
			t.Fatalf("the open ended while the session was held: %v", err)
		case <-ctx.Done():
			t.Fatal("the waiting open never held its marker")
		case <-time.After(10 * time.Millisecond):
		}
	}
	giveUp()
	if err := <-opened; !errors.Is(err, context.Canceled) {
		t.Fatalf("the open that gave up returned %v", err)
	}
	close(free)
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	awaitOpenerMarkerRelease(t, ctx, db)
	took, err := tryPostgresIndexBuild(ctx, db, func(*sql.Conn) error { return nil })
	if err != nil || !took {
		t.Fatalf("the next builder did not take the session (%v, %v)", took, err)
	}
}

func waitingOpenerPID(t *testing.T, ctx context.Context, db queryer) int {
	t.Helper()
	var pid int
	err := db.QueryRowContext(ctx, `SELECT COALESCE(MIN(pid),0) FROM pg_locks
		WHERE locktype='advisory' AND granted AND mode='ShareLock' AND objsubid=2
		AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
		AND classid::bigint=? AND objid::bigint=(hashtext(current_schema())::bigint & 4294967295)`,
		int64(openerWaitingKey)).Scan(&pid)
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func awaitOpenerMarkerRelease(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	// The driver can discard a cancelled connection before PostgreSQL has
	// processed its teardown. A live pooled leak would never clear here.
	deadline, cancel := context.WithTimeout(ctx, indexBuildUnlockTimeout)
	defer cancel()
	for {
		pid := waitingOpenerPID(t, ctx, db)
		if pid == 0 {
			return
		}
		select {
		case <-deadline.Done():
			t.Fatalf("the open that gave up still holds its marker on backend %d", pid)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestOpenReleasesMarkerWhenGrantResultIsLost(t *testing.T) {
	target, ok := NewTestPostgresTarget(t)
	if !ok {
		t.Skip("requires PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	probe, err := sql.Open(PostgresDriverName, target)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	gate, err := probe.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	if _, err := gate.ExecContext(ctx, `SELECT pg_advisory_lock(714012, hashtext(current_schema()))`); err != nil {
		t.Fatal(err)
	}
	// Force PostgreSQL to grant the session lock and stop before sending
	// its result. Only the opener's search path sees this wrapper.
	if _, err := gate.ExecContext(ctx, `CREATE FUNCTION pg_try_advisory_lock_shared(integer,integer)
		RETURNS boolean LANGUAGE plpgsql AS $$
		DECLARE marked boolean;
		BEGIN
			marked := pg_catalog.pg_try_advisory_lock_shared($1,$2);
			PERFORM pg_catalog.pg_advisory_xact_lock(714012, hashtext(current_schema()));
			RETURN marked;
		END $$`); err != nil {
		t.Fatal(err)
	}
	cfg, err := parsePostgresConfig(target)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["search_path"] += ",pg_catalog"
	opener := sql.OpenDB(newPGConnector(cfg, nil))
	defer opener.Close()
	opener.SetMaxOpenConns(1)
	opening, stop := context.WithCancel(ctx)
	defer stop()
	opened := make(chan error, 1)
	go func() { opened <- Migrate(opening, opener) }()
	var pid int
	for pid == 0 {
		pid = waitingOpenerPID(t, ctx, gate)
		if pid != 0 {
			break
		}
		select {
		case err := <-opened:
			t.Fatalf("open returned before the marker was granted: %v", err)
		case <-ctx.Done():
			t.Fatal("the open never held its marker")
		case <-time.After(10 * time.Millisecond):
		}
	}
	// Cancel the SQL statement on the server so the connection itself
	// stays open. This distinguishes unlocking from discarding a session.
	var cancelled bool
	if err := gate.QueryRowContext(ctx, `SELECT pg_cancel_backend(?)`, pid).Scan(&cancelled); err != nil || !cancelled {
		t.Fatalf("cancel backend %d: cancelled=%t err=%v", pid, cancelled, err)
	}
	var pgErr *pgconn.PgError
	if err := <-opened; !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("open did not return the cancelled statement: %v", err)
	}
	var reused int
	if err := opener.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&reused); err != nil || reused != pid {
		t.Fatalf("expected reuse of backend %d, got %d: %v", pid, reused, err)
	}
	if remaining := waitingOpenerPID(t, ctx, gate); remaining != 0 {
		t.Fatalf("backend %d returned to the pool with its marker", remaining)
	}
	took, err := tryPostgresIndexBuild(ctx, probe, func(*sql.Conn) error { return nil })
	if err != nil || !took {
		t.Fatalf("the next builder did not take the session (%v, %v)", took, err)
	}
}
