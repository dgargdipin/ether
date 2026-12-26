package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// onlineChunkConns opens a connection of db for a chunk, and one for a
// client, and reports the chunk's backend.
func onlineChunkConns(t *testing.T, ctx context.Context, db *sql.DB) (chunk, client *sql.Conn, chunkPID int) {
	t.Helper()
	var err error
	if chunk, err = db.Conn(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { chunk.Close() })
	if client, err = db.Conn(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	if err := chunk.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&chunkPID); err != nil {
		t.Fatal(err)
	}
	return chunk, client, chunkPID
}

// waitForLockWait returns once the backend pid waits for a lock.
func waitForLockWait(t *testing.T, ctx context.Context, db *sql.DB, pid int, done chan error) {
	t.Helper()
	for {
		select {
		case err := <-done:
			t.Fatalf("finished before it waited: %v", err)
		default:
		}
		var waiting bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE pid=? AND wait_event_type='Lock')`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
	}
}

// A client transaction that holds a row an online chunk needs, and then
// waits for a row the chunk holds, closes a cycle. The chunk gives way
// before PostgreSQL's deadlock check can pick the client: the client's
// writes all succeed, and the chunk fails as a yield, not an error.
func TestPostgresOnlineChunkGivesWayInALockCycle(t *testing.T) {
	ctx := context.Background()
	db, err := OpenTestPostgres(ctx, pgURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `
CREATE TABLE hold_src(id BIGINT PRIMARY KEY, grp BIGINT NOT NULL);
CREATE TABLE hold_parent(grp BIGINT PRIMARY KEY);
INSERT INTO hold_src VALUES(1,7),(2,8);
CREATE FUNCTION hold_parent_add() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 INSERT INTO hold_parent VALUES(NEW.grp) ON CONFLICT DO NOTHING; RETURN NULL; END $$;
CREATE TRIGGER hold_parent_add AFTER INSERT ON hold_src FOR EACH ROW EXECUTE FUNCTION hold_parent_add();`); err != nil {
		t.Fatal(err)
	}
	chunkConn, clientConn, _ := onlineChunkConns(t, ctx, db)
	online := withOnlineChunks(ctx)

	// The client adds a row of group 7: its trigger adds the parent.
	client, err := clientConn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Rollback()
	if _, err := client.ExecContext(ctx, `INSERT INTO hold_src VALUES(100,7)`); err != nil {
		t.Fatal(err)
	}

	// The chunk holds its range.
	chunk, err := chunkConn.BeginTx(online, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chunk.Rollback()
	if err := postgresChunkLimits(online, chunk, true); err != nil {
		t.Fatal(err)
	}
	if _, err := chunk.ExecContext(online, `SELECT 1 FROM hold_src WHERE id BETWEEN 1 AND 50 ORDER BY id FOR SHARE`); err != nil {
		t.Fatal(err)
	}
	var clientPID int
	if err := client.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&clientPID); err != nil {
		t.Fatal(err)
	}

	// The client writes a row the chunk holds, and waits for it first.
	wrote := make(chan error, 1)
	go func() {
		_, err := client.ExecContext(ctx, `UPDATE hold_src SET grp=9 WHERE id=1`)
		wrote <- err
	}()
	waitForLockWait(t, ctx, db, clientPID, wrote)

	// Then the chunk adds the range's parents and waits for the client's
	// parent: the cycle is closed, with the client waiting longest.
	done := make(chan error, 1)
	go func() {
		_, err := chunk.ExecContext(online, `INSERT INTO hold_parent SELECT DISTINCT grp FROM hold_src WHERE id BETWEEN 1 AND 50 ON CONFLICT DO NOTHING`)
		done <- err
	}()
	err = <-done
	if err == nil || !postgresChunkYielded(online, err) {
		t.Fatalf("the chunk did not give way (%v); the client's write: %v", err, <-wrote)
	}
	if postgresChunkYielded(ctx, err) {
		t.Fatal("an offline chunk's lock error counts as giving way")
	}
	// The runner rolls a chunk that gave way back; the client goes on.
	if err := chunk.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-wrote; err != nil {
		t.Fatalf("the client's write failed: %v", err)
	}
	if err := client.Commit(); err != nil {
		t.Fatalf("the client's commit failed: %v", err)
	}
}

// Writers share a backfill's hold while it is owed and take it again
// without waiting; a chunk takes it exclusive and waits for them, never
// they for it once they hold it. Once the backfill is done the triggers
// take nothing.
func TestPostgresBackfillHoldOrdersWritesAroundAChunk(t *testing.T) {
	ctx := context.Background()
	db, err := OpenTestPostgres(ctx, pgURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const component = "hold_total_backfill"
	if _, err := db.ExecContext(ctx, createMigrationProgress+`;
INSERT INTO schema_migration_progress(component,version,cursor) VALUES('`+component+`',1,'pending');
CREATE TABLE hold_plays(id BIGINT PRIMARY KEY, grp BIGINT NOT NULL);
CREATE TABLE hold_total(grp BIGINT PRIMARY KEY, n BIGINT NOT NULL);
CREATE FUNCTION hold_total_add() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+BackfillHold(component)+`
 INSERT INTO hold_total VALUES(NEW.grp,1) ON CONFLICT(grp) DO UPDATE SET n=hold_total.n+1; RETURN NULL; END $$;
CREATE TRIGGER hold_total_add AFTER INSERT ON hold_plays FOR EACH ROW EXECUTE FUNCTION hold_total_add();`); err != nil {
		t.Fatal(err)
	}
	chunkConn, clientConn, chunkPID := onlineChunkConns(t, ctx, db)
	online := withOnlineChunks(ctx)

	client, err := clientConn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Rollback()
	if _, err := client.ExecContext(ctx, `INSERT INTO hold_plays VALUES(1,5)`); err != nil {
		t.Fatal(err)
	}

	// The chunk waits for the writer that shares the hold.
	chunk, err := chunkConn.BeginTx(online, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chunk.Rollback()
	if err := postgresChunkLimits(online, chunk, false); err != nil {
		t.Fatal(err)
	}
	// Only the statement is unlimited here; the lock wait is not, so the
	// chunk below may give way before the client commits. Wait unbounded
	// for this test's order instead.
	if _, err := chunk.ExecContext(online, `SELECT set_config('lock_timeout','0',true)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		err := HoldBackfill(online, chunk, component)
		if err == nil {
			// Totals the plays it can see, as a chunk does.
			_, err = chunk.ExecContext(online, `INSERT INTO hold_total SELECT grp,COUNT(*) FROM hold_plays GROUP BY grp
 ON CONFLICT(grp) DO UPDATE SET n=excluded.n`)
		}
		done <- err
	}()
	waitForLockWait(t, ctx, db, chunkPID, done)

	// The writer, holding the hold already, writes again without waiting
	// behind the queued chunk.
	if _, err := client.ExecContext(ctx, `INSERT INTO hold_plays VALUES(2,5)`); err != nil {
		t.Fatalf("the client's second write failed: %v", err)
	}
	if err := client.Commit(); err != nil {
		t.Fatalf("the client's commit failed: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the chunk failed: %v", err)
	}

	// A writer that comes after the chunk took the hold waits for it and
	// adds to its total.
	later := make(chan error, 1)
	go func() {
		_, err := db.ExecContext(ctx, `INSERT INTO hold_plays VALUES(3,5)`)
		later <- err
	}()
	if err := chunk.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-later; err != nil {
		t.Fatalf("the later write failed: %v", err)
	}
	var n int64
	if err := db.QueryRowContext(ctx, `SELECT n FROM hold_total WHERE grp=5`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("total %d, %v; want 3", n, err)
	}

	// Done: the mark is gone, and a trigger takes no lock at all.
	if _, err := db.ExecContext(ctx, `DELETE FROM schema_migration_progress WHERE component=?`, component); err != nil {
		t.Fatal(err)
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `INSERT INTO hold_plays VALUES(4,5)`); err != nil {
		t.Fatal(err)
	}
	var held int
	if err := writer.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid()`).Scan(&held); err != nil || held != 0 {
		t.Fatalf("a write after the backfill holds %d advisory locks, %v", held, err)
	}
}

// A writer that does not hold the gate yet, and arrives while a chunk waits
// for it, queues behind the chunk (PostgreSQL grants locks in order). Its
// wait ends when the chunk gives up at lock_timeout: it writes while the
// writer the chunk waited for is still open. It is counted as a write that
// waited for the gate.
func TestPostgresBackfillGateWaitEndsWhenTheChunkGivesUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db, err := OpenTestPostgres(ctx, pgURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const component = "hold_queue_backfill"
	if _, err := db.ExecContext(ctx, createMigrationProgress+`;
INSERT INTO schema_migration_progress(component,version,cursor) VALUES('`+component+`',1,'pending');
CREATE TABLE hold_queue_plays(id BIGINT PRIMARY KEY);
CREATE FUNCTION hold_queue_add() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+BackfillHold(component)+` RETURN NULL; END $$;
CREATE TRIGGER hold_queue_add AFTER INSERT ON hold_queue_plays FOR EACH ROW EXECUTE FUNCTION hold_queue_add();`); err != nil {
		t.Fatal(err)
	}
	chunkConn, firstConn, chunkPID := onlineChunkConns(t, ctx, db)
	secondConn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer secondConn.Close()
	var secondPID int
	if err := secondConn.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&secondPID); err != nil {
		t.Fatal(err)
	}
	census := StartCensus()
	defer census.Stop()

	first, err := firstConn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback()
	if _, err := first.ExecContext(ctx, `INSERT INTO hold_queue_plays VALUES(1)`); err != nil {
		t.Fatal(err)
	}

	online := withOnlineChunks(ctx)
	chunk, err := chunkConn.BeginTx(online, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chunk.Rollback()
	if err := postgresChunkLimits(online, chunk, false); err != nil {
		t.Fatal(err)
	}
	// Long enough for the second writer to queue: the order below is
	// read from the server, not from a clock.
	if _, err := chunk.ExecContext(online, `SELECT set_config('lock_timeout','2s',true)`); err != nil {
		t.Fatal(err)
	}
	gaveUp := make(chan error, 1)
	go func() { gaveUp <- HoldBackfill(online, chunk, component) }()
	waitForLockWait(t, ctx, db, chunkPID, gaveUp)

	wrote := make(chan error, 1)
	go func() {
		_, err := secondConn.ExecContext(ctx, `INSERT INTO hold_queue_plays VALUES(2)`)
		wrote <- err
	}()
	waitForLockWait(t, ctx, db, secondPID, wrote)
	var behindChunk bool
	if err := db.QueryRowContext(ctx, `SELECT ? = ANY(pg_blocking_pids(?))`, chunkPID, secondPID).Scan(&behindChunk); err != nil || !behindChunk {
		t.Fatalf("second writer queued behind chunk = %v, %v", behindChunk, err)
	}

	err = <-gaveUp
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" || !postgresChunkYielded(online, err) {
		t.Fatalf("the chunk did not give up at lock_timeout: %v", err)
	}
	// The first writer is still open: the second one's wait ended with the
	// chunk's.
	if err := <-wrote; err != nil {
		t.Fatalf("the queued write failed: %v", err)
	}
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	if counts := census.Backfill(component + "/1"); counts.GateWaits != 1 || counts.FailedWrites != 0 {
		t.Fatalf("queued write census = %+v, want one gate wait and zero failures", counts)
	}
}
