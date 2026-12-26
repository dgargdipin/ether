package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"
)

// These tests drive PostgreSQL index repair using the indexes of
// catalog_allocated_child and both announced and silent session releases.

const (
	allocatedShow   = "catalog_allocated_child_show"
	allocatedParent = "catalog_allocated_child_parent"
)

func openRepairTest(t *testing.T, ctx context.Context) *sql.DB {
	t.Helper()
	// A database of its own: no other test's build holds the database-wide
	// lock of the session, so each try here meets only this test's holders.
	db, err := OpenMemoryOwnDatabase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if DialectOf(db) != Postgres {
		t.Skip("PostgreSQL only: SQLite builds through the online work queue")
	}
	if current, err := IndexSchemaCurrent(ctx, db); err != nil || !current {
		t.Fatalf("the test schema is not current (%v): nothing would be compared", err)
	}
	return db
}

// holdIndexBuild takes db's index-build session until release is called,
// which returns once the session is released (and the release noted).
func holdIndexBuild(t *testing.T, ctx context.Context, db *sql.DB) (release func()) {
	t.Helper()
	held, free, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		ok, err := TryPostgresIndexBuild(ctx, db, func(*sql.Conn) error {
			close(held)
			<-free
			return nil
		})
		if !ok && err == nil {
			err = errors.New("the session was taken")
		}
		done <- err
	}()
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("could not take the index-build session: %v", err)
	}
	released := false
	release = func() {
		if released {
			return
		}
		released = true
		close(free)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(release)
	return release
}

func dropIndexes(t *testing.T, ctx context.Context, db *sql.DB, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := db.ExecContext(ctx, `DROP INDEX `+name); err != nil {
			t.Fatal(err)
		}
	}
}

func setAfterIndexRepairTry(t *testing.T, fn func(string)) {
	t.Helper()
	afterIndexRepairTry = fn
	t.Cleanup(func() { afterIndexRepairTry = nil })
}

func requireValid(t *testing.T, ctx context.Context, db *sql.DB, name string) {
	t.Helper()
	if valid, err := PostgresIndexValid(ctx, db, name); err != nil || !valid {
		t.Fatalf("%s is not a valid index (%v)", name, err)
	}
}

func TestIndexRepairResumesAfterLegacyOpenerRollsBack(t *testing.T) {
	ctx := t.Context()
	db := openRepairTest(t, ctx)
	dropIndexes(t, ctx, db, allocatedShow)
	opener, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer opener.Rollback()
	if _, err := opener.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, hashtext(current_schema()))`, migrationLockKey); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := RepairMissingIndexes(ctx, db, quietLog())
		done <- err
	}()
	// Observe the actual advisory-lock wait before rolling the opener back.
	// A pass that returns queued would leave no waiter and fails immediately.
	for {
		select {
		case err := <-done:
			t.Fatalf("repair returned while the legacy opener held the lock: %v, %+v", err, IndexRepair(db))
		default:
		}
		var waiting bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
			AND classid=? AND objid=hashtext(current_schema())::oid AND objsubid=2
		)`, migrationLockKey).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := opener.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	requireValid(t, ctx, db, allocatedShow)
	if status := IndexRepair(db); status.Pending() || status.Queued || status.Failed != "" {
		t.Fatalf("status after legacy rollback: %+v", status)
	}
}

// A release that arrives after the pass found the session taken, but before
// the pass says it is queued, is not lost: the pass runs again.
func TestIndexRepairReleaseDuringQueuedPassRunsItAgain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db := openRepairTest(t, ctx)
	dropIndexes(t, ctx, db, allocatedShow)
	release := holdIndexBuild(t, ctx, db)
	tries := 0
	setAfterIndexRepairTry(t, func(string) {
		if tries++; tries == 1 {
			// The holder releases now, between the try and the queued mark.
			release()
		}
	})
	if _, err := RepairMissingIndexes(ctx, db, quietLog()); err != nil {
		t.Fatal(err)
	}
	if tries != 2 {
		t.Fatalf("%d tries of the session; the release during the pass should have run it once more", tries)
	}
	requireValid(t, ctx, db, allocatedShow)
	if status := IndexRepair(db); status.Pending() || status.Queued || status.Failed != "" {
		t.Fatalf("status %+v", status)
	}
}

// An explicit check that arrives during a pass makes the pass run again.
func TestIndexRepairCheckDuringPassRunsItAgain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db := openRepairTest(t, ctx)
	dropIndexes(t, ctx, db, allocatedShow)
	passes := 0
	setAfterIndexRepairTry(t, func(string) {
		if passes++; passes == 1 {
			// Dropped after the pass compared: only another pass sees it.
			dropIndexes(t, ctx, db, allocatedParent)
			if n, err := RepairMissingIndexes(ctx, db, quietLog()); err != nil || n != 1 {
				t.Errorf("a check during the pass: %d, %v", n, err)
			}
		}
	})
	if _, err := RepairMissingIndexes(ctx, db, quietLog()); err != nil {
		t.Fatal(err)
	}
	requireValid(t, ctx, db, allocatedShow)
	requireValid(t, ctx, db, allocatedParent)
}

// A release resumes the repair only when it stopped queued; a pass resumed
// by a release leaves alone an index whose build failed, which only the
// next database check (RepairMissingIndexes) builds again.
func TestIndexRepairResumesOnlyQueuedWorkAndNotFailedBuilds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db := openRepairTest(t, ctx)
	dropIndexes(t, ctx, db, allocatedShow, allocatedParent)
	missing, err := MissingIndexes(ctx, db)
	if err != nil || len(missing) != 2 {
		t.Fatalf("missing %v, %v", missing, err)
	}
	failing, other := missing[0].Name, missing[1].Name
	// A table under the index's name: its build fails, the same way each time.
	if _, err := db.ExecContext(ctx, `CREATE TABLE `+failing+` (x int)`); err != nil {
		t.Fatal(err)
	}

	// Nothing is queued: a release resumes nothing.
	if NoteIndexBuildReleased(db) {
		t.Fatal("a release resumes a repair that never ran")
	}

	// The failing index fails, then the session is taken before the other.
	var tried []string
	var release func()
	setAfterIndexRepairTry(t, func(name string) {
		tried = append(tried, name)
		if name == failing && release == nil {
			release = holdIndexBuild(t, ctx, db)
		}
	})
	if _, err := RepairMissingIndexes(ctx, db, quietLog()); err == nil {
		t.Fatal("the failed build was not reported")
	}
	status := IndexRepair(db)
	if !status.Queued || len(status.Missing) != 2 || !slices.Contains(status.Missing, failing) ||
		status.Failed == "" || status.Failed[:len(failing)] != failing {
		t.Fatalf("after a failure and a taken session: status %+v", status)
	}

	// The release resumes the pass, which builds the other and does not
	// try the failed one again.
	tried = nil
	release()
	if !slices.Equal(tried, nil) {
		t.Fatalf("tries %v before the resume", tried)
	}
	if n, err := ResumeIndexRepair(ctx, db, quietLog()); err != nil || n != 2 {
		t.Fatalf("resume: %d, %v", n, err)
	}
	if !slices.Equal(tried, []string{other}) {
		t.Fatalf("the resumed pass tried %v, want only %s", tried, other)
	}
	requireValid(t, ctx, db, other)
	status = IndexRepair(db)
	if status.Queued || !slices.Equal(status.Missing, []string{failing}) || status.Failed == "" {
		t.Fatalf("after the resume: status %+v", status)
	}

	// A release compares the list again, since the holder may have built
	// it, but does not try the failed build again.
	tried = nil
	holdIndexBuild(t, ctx, db)()
	if !NoteIndexBuildReleased(db) {
		t.Fatal("a release does not compare a list that still names a missing index")
	}
	if n, err := ResumeIndexRepair(ctx, db, quietLog()); err != nil || n != 1 {
		t.Fatalf("resume with a failed build left: %d, %v", n, err)
	}
	if len(tried) != 0 {
		t.Fatalf("the resumed pass tried the failed build again: %v", tried)
	}
	if status := IndexRepair(db); status.Queued || !slices.Equal(status.Missing, []string{failing}) || status.Failed == "" {
		t.Fatalf("after a release: status %+v", status)
	}

	// The next database check builds it once the cause is gone.
	if _, err := db.ExecContext(ctx, `DROP TABLE `+failing); err != nil {
		t.Fatal(err)
	}
	tried = nil
	if n, err := RepairMissingIndexes(ctx, db, quietLog()); err != nil || n != 1 {
		t.Fatalf("check: %d, %v", n, err)
	}
	if !slices.Equal(tried, []string{failing}) {
		t.Fatalf("the check tried %v", tried)
	}
	requireValid(t, ctx, db, failing)
	if status := IndexRepair(db); status.Pending() || status.Queued || status.Failed != "" {
		t.Fatalf("after the check: status %+v", status)
	}
}

// A lock timeout in the repair's own check inside the session is a failure
// of that index, not "queued": no other builder holds the session, so no
// release would ever resume it.
func TestIndexRepairLockTimeoutIsAFailureNotQueued(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db := openRepairTest(t, ctx)
	dropIndexes(t, ctx, db, allocatedShow)
	// The check inside the session compares the table's other index with
	// the missing one under the session's lock timeout; an exclusive lock
	// on the table, taken once the pass has compared, makes it time out.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	beforeIndexRepairTry = func(string) {
		if _, err := tx.ExecContext(ctx, `LOCK TABLE catalog_allocated_child IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { beforeIndexRepairTry = nil })
	_, err = RepairMissingIndexes(ctx, db, quietLog())
	if !postgresLockConflict(err) {
		t.Fatalf("the check inside the session did not meet the lock: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	status := IndexRepair(db)
	if status.Queued || !slices.Equal(status.Missing, []string{allocatedShow}) || status.Failed == "" {
		t.Fatalf("after a lock timeout: status %+v", status)
	}
	// A release compares again and leaves the failed build alone.
	var tried []string
	setAfterIndexRepairTry(t, func(name string) { tried = append(tried, name) })
	beforeIndexRepairTry = nil
	if !NoteIndexBuildReleased(db) {
		t.Fatal("a release does not compare a list that still names a missing index")
	}
	if _, err := ResumeIndexRepair(ctx, db, quietLog()); err != nil || len(tried) != 0 {
		t.Fatalf("the resumed pass tried the failed build again (%v): %v", err, tried)
	}
}

// In a cluster only the leader runs the scheduled database check, and the
// console shows no Check again: a follower whose build failed hears the
// leader's release of the session, compares with the live schema and drops
// the index the leader has built since, with its failure.
func TestIndexRepairReleaseClearsAFailedIndexAnotherNodeBuilt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db := openRepairTest(t, ctx)
	dropIndexes(t, ctx, db, allocatedShow)
	missing, err := MissingIndexes(ctx, db)
	if err != nil || len(missing) != 1 {
		t.Fatalf("missing %v, %v", missing, err)
	}
	// A table under the index's name: this node's build fails.
	if _, err := db.ExecContext(ctx, `CREATE TABLE `+allocatedShow+` (x int)`); err != nil {
		t.Fatal(err)
	}
	if _, err := RepairMissingIndexes(ctx, db, quietLog()); err == nil {
		t.Fatal("the failed build was not reported")
	}
	if status := IndexRepair(db); status.Failed == "" || !slices.Equal(status.Missing, []string{allocatedShow}) {
		t.Fatalf("after the failed build: status %+v", status)
	}
	// The cause goes and the leader builds the index, then releases its
	// session.
	if _, err := db.ExecContext(ctx, `DROP TABLE `+allocatedShow); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX `+allocatedShow+` `+missing[0].Def); err != nil {
		t.Fatal(err)
	}
	var tried []string
	setAfterIndexRepairTry(t, func(name string) { tried = append(tried, name) })
	if !NoteIndexBuildReleased(db) {
		t.Fatal("the leader's release does not resume a node that lists a failed index")
	}
	if _, err := ResumeIndexRepair(ctx, db, quietLog()); err != nil {
		t.Fatal(err)
	}
	if len(tried) != 0 {
		t.Fatalf("the resumed pass took the session: %v", tried)
	}
	if status := IndexRepair(db); status.Pending() || status.Failed != "" || status.Queued {
		t.Fatalf("after the leader built it: status %+v", status)
	}
	// Nothing left: a release resumes nothing.
	if NoteIndexBuildReleased(db) {
		t.Fatal("a release resumes a repair with nothing left")
	}
}
