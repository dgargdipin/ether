package store

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// What an online upgrade does with a migration that fails.
//
// These tests give the registry migrations of their own, create a database
// as the release before them left it, and upgrade it the way a server opens
// it. They then do what the server's loops do after it listens, one turn at
// a time, so that nothing here waits for a clock: the queue and the index
// builder are asked what is due at a time the test names.

func quietOnlineLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestOnlineUpgradeWaitsForAnExistingBackupReader(t *testing.T) {
	onlineTestRegistry(t)
	path := releasedDatabase(t, `CREATE TABLE hold_rows(id INTEGER PRIMARY KEY, v BLOB NOT NULL); INSERT INTO hold_rows VALUES(1, X'00');`)
	const name = "backup_wait_fixture"
	Register(name, 1, "")
	RegisterSQLiteChunks(name, 1, func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			return "ready", false, nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE hold_rows SET v=X'01' WHERE id=1`)
		return "", err == nil, err
	})
	db := mustOpenOnline(t, path)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	queue := onlineWorkOf(db)
	then := time.Now().Add(-2 * upgradeStallAfter)
	queue.mu.Lock()
	queue.progress = then
	queue.mu.Unlock()
	// Opening the fixture also finished a real integrity read.
	gate := gateOfDB(ctx, db)
	gate.mu.Lock()
	gate.walReadEnded = then
	gate.mu.Unlock()
	if status := OnlineUpgrade(ctx, db); status.Stalled < upgradeStallAfter {
		t.Fatalf("fixture must have reached the stall threshold: %+v", status)
	}
	firstRead := BeginLongRead(db, BackupRead)
	if status := OnlineUpgrade(ctx, db); status.WaitingRead != BackupRead || status.Stalled != 0 {
		firstRead()
		t.Fatalf("announced backup must cancel the stall report: %+v", status)
	}
	firstRead()
	if status := OnlineUpgrade(ctx, db); status.WaitingRead != "" || status.Stalled != 0 || !status.Pending() {
		t.Fatalf("ending the backup must restart the stall clock before any upgrade runs: %+v", status)
	}
	end := sync.OnceFunc(BeginLongRead(db, BackupRead))
	defer end()
	closeReader := sync.OnceFunc(pinSnapshot(t, db))
	defer closeReader()
	entered, result := make(chan struct{}), make(chan error, 1)
	wait := snapshotWaitContext{ctx, sync.OnceFunc(func() { close(entered) })}
	go func() { result <- FinishOnlineUpgrade(wait, db) }()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("upgrade returned while backup held a read: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if status := OnlineUpgrade(ctx, db); status.WaitingRead != BackupRead || status.Done != 0 {
		t.Fatalf("upgrade did not wait for the backup: %+v", status)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hold_rows VALUES(2, X'00')`); err != nil {
		t.Fatalf("foreground write during backup: %v", err)
	}
	if got := onlineCount(t, db, `SELECT count(*) FROM hold_rows WHERE v=X'01'`); got != 0 {
		t.Fatal("upgrade wrote before backup ended")
	}
	closeReader()
	end()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if status := OnlineUpgrade(ctx, db); status.Pending() || status.WaitingRead != "" || status.Done == 0 {
		t.Fatalf("upgrade did not resume after backup: %+v", status)
	}
}

func TestOnlineUpgradeReportsIndexMismatchAfterRestart(t *testing.T) {
	onlineTestRegistry(t)
	path := releasedDatabase(t, `
		CREATE TABLE mismatch_fixture(id INTEGER PRIMARY KEY, value TEXT);
		INSERT INTO mismatch_fixture VALUES(1,'a'),(2,'b'),(3,'c');
		CREATE INDEX mismatch_fixture_index ON mismatch_fixture(CASE WHEN id=2 THEN 'x' ELSE value END);
		PRAGMA writable_schema=ON;
		UPDATE sqlite_schema SET sql='CREATE INDEX mismatch_fixture_index ON mismatch_fixture(value)'
			WHERE name='mismatch_fixture_index';
		PRAGMA schema_version=999;
		PRAGMA writable_schema=OFF;`)
	const component = "online_index_mismatch_fixture"
	Register(component, 1, "")
	RegisterSQLiteChunks(component, 1, func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			return "delete", false, nil
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM mismatch_fixture WHERE id=2`)
		return "", err == nil, err
	})
	ctx := t.Context()
	for range 2 {
		db := mustOpenOnline(t, path)
		if status := OnlineUpgrade(ctx, db); !status.Pending() || status.IndexMismatch != "" {
			t.Fatalf("start should report pending without inventing a check result: %+v", status)
		}
		err := FinishOnlineUpgrade(ctx, db)
		if !IsSQLiteIndexCorrupt(err) {
			t.Fatalf("fixture did not hit SQLite's index mismatch: %v", err)
		}
		status := OnlineUpgrade(ctx, db)
		if !status.Pending() || !slices.Contains(status.Failed, status.IndexMismatch) ||
			!strings.Contains(status.IndexMismatch, "SQLite reported an index mismatch") {
			t.Fatalf("runtime mismatch not reported: %+v", status)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// onlineTestRegistry lets a test register migrations beside the ones the
// package's tests registered, and takes them away again.
func onlineTestRegistry(t *testing.T) {
	t.Helper()
	regMu.Lock()
	savedMigrations := slices.Clone(migrations)
	savedDependencies := make(map[string]map[string]bool, len(dependencies))
	for component, needs := range dependencies {
		savedDependencies[component] = maps.Clone(needs)
	}
	regMu.Unlock()
	t.Cleanup(func() {
		regMu.Lock()
		migrations, dependencies = savedMigrations, savedDependencies
		regMu.Unlock()
	})
}

// releasedDatabase creates a database that holds every migration registered
// so far, runs seed on it and closes it. It returns the path of its file.
func releasedDatabase(t *testing.T, seed string) string {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := openSQLiteWithOptions(ctx, path, Options{Logger: quietOnlineLog()})
	if err != nil {
		t.Fatalf("create the released database: %v", err)
	}
	if _, err := db.ExecContext(ctx, seed); err != nil {
		db.Close()
		t.Fatalf("seed the released database: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// openOnline opens the database the way a server does before it listens.
func openOnline(path string) (*sql.DB, error) {
	return openSQLiteWithOptions(context.Background(), path,
		Options{Logger: quietOnlineLog(), OnlineUpgrade: true, DeferPlannerStats: true})
}

func mustOpenOnline(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := openOnline(path)
	if err != nil {
		t.Fatalf("open as a server: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// rawSQLite opens the file without the store, as a tool outside Ether does.
func rawSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	return raw
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func onlineCount(t *testing.T, q rowQuerier, query string, args ...any) int {
	t.Helper()
	var n int
	if err := q.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func recorded(t *testing.T, q rowQuerier, component string, version int) bool {
	t.Helper()
	return onlineCount(t, q, `SELECT COUNT(*) FROM schema_migrations WHERE component=? AND version=?`, component, version) == 1
}

// begun reports whether the migration has the row that marks it as begun by
// an online upgrade and not finished.
func begun(t *testing.T, q rowQuerier, component string, version int) bool {
	t.Helper()
	if onlineCount(t, q, `SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name='schema_migration_progress'`) == 0 {
		return false
	}
	return onlineCount(t, q, `SELECT COUNT(*) FROM schema_migration_progress WHERE component=? AND version=?`, component, version) == 1
}

// indexSQL is the statement the schema keeps for an index, "" without one.
func indexSQL(t *testing.T, q rowQuerier, name string) string {
	t.Helper()
	var statement string
	err := q.QueryRowContext(context.Background(), `SELECT COALESCE(sql,'') FROM sqlite_schema WHERE type='index' AND name=?`, name).Scan(&statement)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("index %s: %v", name, err)
	}
	return statement
}

// keptIndexShape is the shape of the plain index a statement from the schema
// defines, "" for no statement.
func keptIndexShape(t *testing.T, statement string) string {
	t.Helper()
	if statement == "" {
		return ""
	}
	shape, ok := storedIndexShape(statement)
	if !ok {
		t.Fatalf("%q does not define a plain index", statement)
	}
	return shape
}

func tableExists(t *testing.T, q rowQuerier, name string) bool {
	t.Helper()
	return onlineCount(t, q, `SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name=?`, name) == 1
}

func wantApplied(t *testing.T, db *sql.DB, component string, version int, want bool) {
	t.Helper()
	got, err := Applied(context.Background(), db, component, version)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("Applied(%s/%d) is %v, want %v", component, version, got, want)
	}
	if got := recorded(t, db, component, version); got != want {
		t.Errorf("%s/%d recorded is %v, want %v", component, version, got, want)
	}
}

func wantFailed(t *testing.T, db *sql.DB, want ...string) {
	t.Helper()
	got := OnlineUpgrade(context.Background(), db).Failed
	if !slices.Equal(got, want) {
		t.Errorf("the upgrade reports %q as failed, want %q", got, want)
	}
}

// onlineTurn runs the unit of online work that is due at now and returns its
// name and what it failed with, as the serving loop does for every turn.
// The name is "" when nothing is due.
func onlineTurn(db *sql.DB, now time.Time) (string, error) {
	return onlineTurnContext(context.Background(), db, now)
}

func onlineTurnContext(ctx context.Context, db *sql.DB, now time.Time) (string, error) {
	w := onlineWorkOf(db)
	key, step, _ := w.take(now, false)
	if step == nil {
		return "", nil
	}
	done, err := step(ctx, db)
	w.finish(key, done, err)
	return key, err
}

func TestOnlineRetryDelayDoublesToItsCap(t *testing.T) {
	for failures, want := range map[int]time.Duration{
		0: time.Second, 1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 4: 8 * time.Second,
		5: 16 * time.Second, 6: 32 * time.Second, 7: time.Minute, 8: time.Minute, 500: time.Minute,
	} {
		if got := onlineRetryDelay(failures); got != want {
			t.Errorf("after %d failures in a row the next attempt waits %s, want %s", failures, got, want)
		}
	}
	if onlineRetryCap != time.Minute {
		t.Errorf("the longest wait is %s, want a minute", onlineRetryCap)
	}
}

// The index a migration built has to be told from another index of its name
// by what SQLite keeps of the statement, whichever way the statement ran.
func TestOnlineIndexShapeIsWhatSQLiteKeeps(t *testing.T) {
	ctx := context.Background()
	raw := rawSQLite(t, filepath.Join(t.TempDir(), "shape.db"))
	defer raw.Close()
	if _, err := raw.ExecContext(ctx, `CREATE TABLE shape_items(id INTEGER PRIMARY KEY, kind TEXT NOT NULL, rank INTEGER NOT NULL, label TEXT NOT NULL);
		INSERT INTO shape_items(id,kind,rank,label) VALUES (1,'a',1,'x'),(2,'b',2,'y');`); err != nil {
		t.Fatal(err)
	}
	for name, statement := range map[string]string{
		"shape_plain":    `CREATE INDEX shape_plain ON shape_items(kind, rank)`,
		"shape_optional": `CREATE INDEX IF NOT EXISTS shape_optional ON shape_items(kind)`,
		"shape_partial":  `CREATE INDEX shape_partial ON shape_items(rank DESC) WHERE kind='it''s; -- not a comment' AND rank>0`,
		"shape_layout":   "CREATE INDEX shape_layout\n\tON shape_items (\n\t\tkind,   -- the kind\n\t\trank /* then the rank */\n\t)\n\tWHERE rank > 0",
		"shape_quoted":   `CREATE INDEX "shape_quoted" ON "shape_items"("kind" COLLATE NOCASE, lower(label))`,
		"shape_lower":    `create index shape_lower on shape_items(label)`,
	} {
		ops := onlineIndexOps(migration{component: "shape", version: 1, sql: statement + ";"})
		if len(ops) != 1 || ops[0].name != name || ops[0].drop {
			t.Errorf("%s: read as %+v", name, ops)
			continue
		}
		// The statement as the script has it, which an offline upgrade runs,
		// and then as the online builder runs it.
		for how, run := range map[string]string{"as written": statement, "as the online builder runs it": ops[0].sql} {
			if _, err := raw.ExecContext(ctx, run); err != nil {
				t.Errorf("%s %s: %v", name, how, err)
				continue
			}
			kept := indexSQL(t, raw, name)
			if shape, ok := storedIndexShape(kept); !ok || shape != ops[0].shape {
				t.Errorf("%s %s: SQLite keeps %q, read as %q (%v); the migration has %q", name, how, kept, shape, ok, ops[0].shape)
			}
			done, err := indexOpsDone(ctx, raw, ops)
			if err != nil || len(done) != 1 || !done[0] {
				t.Errorf("%s %s: the migration's own index is not taken for its own: %v %v", name, how, done, err)
			}
			if _, err := raw.ExecContext(ctx, `DROP INDEX `+name); err != nil {
				t.Fatal(err)
			}
		}
	}
	// SQLite rewrites what it keeps of an index when its table or one of its
	// columns is renamed. The index is still the migration's own.
	moved := onlineIndexOps(migration{component: "shape", version: 4, sql: "CREATE INDEX shape_moved ON shape_items (kind, rank)\n\tWHERE rank > 0;"})
	if len(moved) != 1 || moved[0].table != "shape_items" {
		t.Fatalf("shape_moved: read as %+v", moved)
	}
	for _, statement := range []string{
		moved[0].sql,
		`ALTER TABLE shape_items RENAME TO shape_things`,
		`ALTER TABLE shape_things RENAME TO shape_items`,
		`ALTER TABLE shape_items RENAME COLUMN rank TO position`,
		`ALTER TABLE shape_items RENAME COLUMN position TO rank`,
	} {
		if _, err := raw.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	if done, err := indexOpsDone(ctx, raw, moved); err != nil || !done[0] {
		t.Errorf("after its table and a column were renamed and renamed back SQLite keeps %q, which is not taken for the migration's index: %v %v",
			indexSQL(t, raw, "shape_moved"), done, err)
	}
	// So is the same index written another way: what moves a table to a new
	// one creates its indexes again in a layout of its own.
	for _, same := range []string{
		`CREATE INDEX shape_moved ON shape_items(kind,rank) WHERE rank>0`,
		`create index shape_moved on "SHAPE_ITEMS" ( "Kind" , RANK ) where RANK > 0`,
	} {
		if _, err := raw.ExecContext(ctx, `DROP INDEX shape_moved; `+same); err != nil {
			t.Fatalf("%s: %v", same, err)
		}
		if done, err := indexOpsDone(ctx, raw, moved); err != nil || !done[0] {
			t.Errorf("%s is not taken for the migration's index: %v %v", same, done, err)
		}
	}
	// A unique index and an index on something else are not the migration's.
	ops := onlineIndexOps(migration{component: "shape", version: 2, sql: `CREATE INDEX shape_taken ON shape_items(kind, rank);`})
	for _, foreign := range []string{
		`CREATE UNIQUE INDEX shape_taken ON shape_items(kind, rank)`,
		`CREATE INDEX shape_taken ON shape_items(kind)`,
		`CREATE INDEX shape_taken ON shape_items(rank, kind)`,
		`CREATE INDEX shape_taken ON shape_items(kind, rank DESC)`,
		`CREATE INDEX shape_taken ON shape_items(kind, rank) WHERE rank>0`,
		`CREATE INDEX shape_taken ON shape_items(kind, label)`,
		`CREATE INDEX SHAPE_TAKEN ON shape_items(label)`,
	} {
		if _, err := raw.ExecContext(ctx, foreign); err != nil {
			t.Fatal(err)
		}
		if done, err := indexOpsDone(ctx, raw, ops); err == nil || !strings.Contains(err.Error(), "shape_taken") {
			t.Errorf("%s was taken for the migration's index: %v %v", foreign, done, err)
		}
		if _, err := raw.ExecContext(ctx, `DROP INDEX shape_taken`); err != nil {
			t.Fatal(err)
		}
	}
	// A statement with IF NOT EXISTS takes the index it finds, as SQLite does.
	optional := onlineIndexOps(migration{component: "shape", version: 3, sql: `CREATE INDEX IF NOT EXISTS shape_taken ON shape_items(kind, rank);`})
	if _, err := raw.ExecContext(ctx, `CREATE INDEX shape_taken ON shape_items(label)`); err != nil {
		t.Fatal(err)
	}
	if done, err := indexOpsDone(ctx, raw, optional); err != nil || !done[0] {
		t.Errorf("IF NOT EXISTS did not take the index it found: %v %v", done, err)
	}
}

const onlineTakenIndexes = `
	CREATE INDEX onlinetaken_kind ON onlinetaken_items(kind, rank);
	CREATE INDEX onlinetaken_rank ON onlinetaken_items(rank) WHERE rank>0;`

const onlineTakenItems = `CREATE TABLE onlinetaken_items(id INTEGER PRIMARY KEY, kind TEXT NOT NULL, rank INTEGER NOT NULL, label TEXT NOT NULL);`

const onlineTakenCause = "index onlinetaken_kind already exists and is not the index this migration creates"

// An index that is not the migration's has the name of its first index when
// the upgrade starts, and the migration is applied before the server listens:
// offline every migration is, and as a server this one keeps its place
// because a later migration names one of its indexes. It fails while the
// database opens, either way, and nothing of it is left behind.
func TestOnlineIndexMigrationFailsBeforeListeningWhenItsNameIsTaken(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	Register("onlinetaken", 1, onlineTakenItems)
	path := releasedDatabase(t, `INSERT INTO onlinetaken_items(id,kind,rank,label) VALUES (1,'a',1,'x'),(2,'b',2,'y'),(3,'a',3,'z')`)
	Register("onlinetaken", 2, onlineTakenIndexes)
	// Written to run after onlinetaken/2: it replaces one of its indexes.
	Register("onlinetaken", 3, `DROP INDEX onlinetaken_rank; CREATE INDEX onlinetaken_rank ON onlinetaken_items(rank);`)

	raw := rawSQLite(t, path)
	if _, err := raw.ExecContext(ctx, `CREATE INDEX onlinetaken_kind ON onlinetaken_items(label)`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	for _, attempt := range []struct {
		how  string
		open func() (*sql.DB, error)
	}{
		{"offline", func() (*sql.DB, error) { return openSQLiteWithOptions(ctx, path, Options{Logger: quietOnlineLog()}) }},
		{"as a server", func() (*sql.DB, error) { return openOnline(path) }},
	} {
		how := attempt.how
		db, err := attempt.open()
		if err == nil {
			db.Close()
			t.Fatalf("%s: the upgrade took an index that is not its own for onlinetaken/2", how)
		}
		if !strings.Contains(err.Error(), "onlinetaken/2") || !strings.Contains(err.Error(), onlineTakenCause) {
			t.Fatalf("%s: %v", how, err)
		}
		raw := rawSQLite(t, path)
		if recorded(t, raw, "onlinetaken", 2) || recorded(t, raw, "onlinetaken", 3) {
			t.Errorf("%s: the failed migration, or the one after it, was recorded", how)
		}
		if begun(t, raw, "onlinetaken", 2) {
			t.Errorf("%s: the failed migration was left as begun", how)
		}
		if got := indexSQL(t, raw, "onlinetaken_rank"); got != "" {
			t.Errorf("%s: the failed migration left its second index: %s", how, got)
		}
		if got := indexSQL(t, raw, "onlinetaken_kind"); !strings.Contains(got, "(label)") {
			t.Errorf("%s: the index that was there is now %q", how, got)
		}
		if got := onlineCount(t, raw, `SELECT COUNT(*) FROM onlinetaken_items`); got != 3 {
			t.Errorf("%s: %d rows left of 3", how, got)
		}
		raw.Close()
	}

	// Without that index the same upgrade applies both migrations in their
	// order before the server listens, and leaves nothing for afterwards.
	raw = rawSQLite(t, path)
	if _, err := raw.ExecContext(ctx, `DROP INDEX onlinetaken_kind`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	db := mustOpenOnline(t, path)
	if status := OnlineUpgrade(ctx, db); status.Steps != 0 || status.Pending() || len(status.Failed) != 0 {
		t.Fatalf("after the open the upgrade is %+v, want nothing left", status)
	}
	wantApplied(t, db, "onlinetaken", 2, true)
	wantApplied(t, db, "onlinetaken", 3, true)
	if got := indexSQL(t, db, "onlinetaken_kind"); !strings.Contains(got, "(kind, rank)") {
		t.Errorf("onlinetaken_kind is %q", got)
	}
	if got := indexSQL(t, db, "onlinetaken_rank"); !strings.HasSuffix(got, "onlinetaken_items(rank)") {
		t.Errorf("onlinetaken_rank is %q, want the index of onlinetaken/3", got)
	}
}

// The same index is in the way of a migration that is built after the server
// listens. The server starts all the same. The migration fails where it runs
// and is built once the name is free.
func TestOnlineIndexMigrationWhoseNameIsTakenDoesNotStopTheServer(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	Register("onlinetaken", 1, onlineTakenItems)
	path := releasedDatabase(t, `INSERT INTO onlinetaken_items(id,kind,rank,label) VALUES (1,'a',1,'x'),(2,'b',2,'y'),(3,'a',3,'z')`)
	Register("onlinetaken", 2, onlineTakenIndexes)

	raw := rawSQLite(t, path)
	if _, err := raw.ExecContext(ctx, `CREATE INDEX onlinetaken_kind ON onlinetaken_items(label)`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	db := mustOpenOnline(t, path)
	if status := OnlineUpgrade(ctx, db); status.Steps != 1 || status.Done != 0 || !status.Pending() || len(status.Failed) != 0 {
		t.Fatalf("after the open the upgrade is %+v, want one step left and nothing tried", status)
	}
	wantApplied(t, db, "onlinetaken", 2, false)
	if !begun(t, db, "onlinetaken", 2) {
		t.Error("the deferred migration is not marked as begun")
	}
	for attempt := 1; attempt <= 2; attempt++ {
		err := FinishOnlineUpgrade(ctx, db)
		if err == nil || !strings.Contains(err.Error(), "onlinetaken/2") || !strings.Contains(err.Error(), onlineTakenCause) {
			t.Fatalf("attempt %d reported %v", attempt, err)
		}
		wantApplied(t, db, "onlinetaken", 2, false)
		if !begun(t, db, "onlinetaken", 2) {
			t.Error("the failed migration is no longer marked as begun; a restart would not continue it")
		}
		if got := indexSQL(t, db, "onlinetaken_rank"); got != "" {
			t.Errorf("the failed migration built its second index: %s", got)
		}
		if got := indexSQL(t, db, "onlinetaken_kind"); !strings.Contains(got, "(label)") {
			t.Errorf("the index that was there is now %q", got)
		}
		if got := onlineCount(t, db, `SELECT COUNT(*) FROM onlinetaken_items`); got != 3 {
			t.Errorf("%d rows left of 3", got)
		}
		if status := OnlineUpgrade(ctx, db); status.Steps != 1 || status.Done != 0 || !status.Pending() {
			t.Errorf("the upgrade is %+v, want its one step left", status)
		}
		wantFailed(t, db, "onlinetaken/2: "+onlineTakenCause)
	}

	if _, err := db.ExecContext(ctx, `DROP INDEX onlinetaken_kind`); err != nil {
		t.Fatal(err)
	}
	if err := FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatalf("finish the upgrade: %v", err)
	}
	wantApplied(t, db, "onlinetaken", 2, true)
	if begun(t, db, "onlinetaken", 2) {
		t.Error("the finished migration is still marked as begun")
	}
	if got := indexSQL(t, db, "onlinetaken_kind"); !strings.Contains(got, "(kind, rank)") {
		t.Errorf("onlinetaken_kind is %q", got)
	}
	if got := indexSQL(t, db, "onlinetaken_rank"); !strings.Contains(got, "WHERE rank>0") {
		t.Errorf("onlinetaken_rank is %q", got)
	}
	if status := OnlineUpgrade(ctx, db); status.Pending() || len(status.Failed) != 0 {
		t.Errorf("the finished upgrade is %+v", status)
	}
}

// A migration that only builds indexes is applied in its place, before the
// server listens, when a later migration of the upgrade takes away what its
// index is built on. Built afterwards it would find the table gone, or the
// column under another name, and could never be finished.
func TestOnlineIndexMigrationKeepsItsPlaceBeforeItsTableChanges(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name     string
		follower string
		deferred bool
		// index is what the finished upgrade keeps of the index, "" when it
		// is gone with its table.
		index string
	}{
		{"the table is dropped", `DROP TABLE onlineplace_items;`, false, ""},
		{"the table is dropped if it exists", `CREATE TABLE onlineplace_other(id INTEGER PRIMARY KEY); DROP TABLE IF EXISTS "onlineplace_items";`, false, ""},
		{"the table is renamed", `ALTER TABLE onlineplace_items RENAME TO onlineplace_things;`, false, "onlineplace_things"},
		{"its column is renamed", `ALTER TABLE onlineplace_items RENAME COLUMN kind TO sort;`, false, "sort"},
		{"another column is renamed", `ALTER TABLE onlineplace_items RENAME COLUMN label TO title;`, true, "kind"},
		{"another column is dropped", `ALTER TABLE onlineplace_items DROP COLUMN label;`, true, "kind"},
		{"a column is added", `ALTER TABLE onlineplace_items ADD COLUMN note TEXT NOT NULL DEFAULT '';`, true, "kind"},
		{"another table is dropped", `CREATE TABLE onlineplace_other(id INTEGER PRIMARY KEY); DROP TABLE onlineplace_other;`, true, "kind"},
	} {
		t.Run(c.name, func(t *testing.T) {
			onlineTestRegistry(t)
			Register("onlineplace", 1, `CREATE TABLE onlineplace_items(id INTEGER PRIMARY KEY, kind TEXT NOT NULL, rank INTEGER NOT NULL, label TEXT NOT NULL);`)
			const seed = `INSERT INTO onlineplace_items(id,kind,rank,label) VALUES (1,'a',1,'x'),(2,'b',2,'y')`
			path, twin := releasedDatabase(t, seed), releasedDatabase(t, seed)
			Register("onlineplace", 2, `CREATE INDEX onlineplace_kind ON onlineplace_items(kind, rank) WHERE rank>0;`)
			Register("onlineplace", 3, c.follower)

			// The guardrail reads the same decision from the scripts.
			since := KnownMigrations()
			since["onlineplace"] = 1
			for _, script := range MigrationScripts(since) {
				if script.Component == "onlineplace" && script.Version == 2 && script.IndexOnly != c.deferred {
					t.Errorf("MigrationScripts has onlineplace/2 as built after listening: %v, want %v", script.IndexOnly, c.deferred)
				}
			}

			db := mustOpenOnline(t, path)
			status := OnlineUpgrade(ctx, db)
			if c.deferred {
				if status.Steps != 1 || status.Done != 0 {
					t.Fatalf("after the open the upgrade is %+v, want the index left for afterwards", status)
				}
				wantApplied(t, db, "onlineplace", 2, false)
			} else if status.Steps != 0 || status.Pending() {
				t.Fatalf("after the open the upgrade is %+v, want nothing left for afterwards", status)
			}
			// The migration after it is applied before the server listens in
			// both cases.
			wantApplied(t, db, "onlineplace", 3, true)
			if err := FinishOnlineUpgrade(ctx, db); err != nil {
				t.Fatalf("finish the upgrade: %v", err)
			}
			wantApplied(t, db, "onlineplace", 2, true)
			if status := OnlineUpgrade(ctx, db); status.Pending() || len(status.Failed) != 0 {
				t.Errorf("the finished upgrade is %+v", status)
			}
			got := indexSQL(t, db, "onlineplace_kind")
			if c.index == "" && got != "" {
				t.Errorf("the index outlived its table: %s", got)
			}
			if c.index != "" && !strings.Contains(got, c.index) {
				t.Errorf("the finished upgrade keeps %q of the index, want it to name %s", got, c.index)
			}

			// An offline upgrade of the same database leaves the same index.
			offline, err := openSQLiteWithOptions(ctx, twin, Options{Logger: quietOnlineLog()})
			if err != nil {
				t.Fatalf("offline upgrade: %v", err)
			}
			defer offline.Close()
			if want := indexSQL(t, offline, "onlineplace_kind"); keptIndexShape(t, got) != keptIndexShape(t, want) {
				t.Errorf("the index is %q after the upgrade as a server and %q after an offline one", got, want)
			}
		})
	}
}

// A migration applied by Go code has no script to read. What its code does
// to the schema by name is declared (RegisterSQLiteSchemaChanges), and an
// index-only migration before it keeps its place exactly as it does before a
// script that does the same: collections/15 drops in Go the two indexes
// collections/13 and /14 build.
func TestOnlineIndexMigrationKeepsItsPlaceBeforeGoCode(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name     string
		code     string // what the Go code of the later migration runs
		declared string
		deferred bool
		index    bool // whether the finished upgrade keeps the index
	}{
		{"it drops the index", `DROP INDEX onlinego_kind;`, `DROP INDEX onlinego_kind;`, false, false},
		{"it drops the table", `DROP TABLE onlinego_items;`, `DROP TABLE onlinego_items;`, false, false},
		{"it drops and builds the index again", `DROP INDEX onlinego_kind; CREATE INDEX onlinego_kind ON onlinego_items(kind);`,
			`DROP INDEX onlinego_kind; CREATE INDEX onlinego_kind ON onlinego_items(kind);`, false, true},
		{"it adds a column", `ALTER TABLE onlinego_items ADD COLUMN note TEXT NOT NULL DEFAULT '';`, "", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			onlineTestRegistry(t)
			Register("onlinego", 1, `CREATE TABLE onlinego_items(id INTEGER PRIMARY KEY, kind TEXT NOT NULL, rank INTEGER NOT NULL);`)
			const seed = `INSERT INTO onlinego_items(id,kind,rank) VALUES (1,'a',1),(2,'b',2)`
			path, twin := releasedDatabase(t, seed), releasedDatabase(t, seed)
			Register("onlinego", 2, `CREATE INDEX onlinego_kind ON onlinego_items(kind, rank) WHERE rank>0;`)
			Register("onlinego", 3, `SELECT 1;`)
			RegisterSQLiteApply("onlinego", 3, func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, c.code)
				return err
			})
			if c.declared != "" {
				RegisterSQLiteSchemaChanges("onlinego", 3, c.declared)
			}

			since := KnownMigrations()
			since["onlinego"] = 1
			for _, script := range MigrationScripts(since) {
				if script.Component == "onlinego" && script.Version == 2 && script.IndexOnly != c.deferred {
					t.Errorf("MigrationScripts has onlinego/2 as built after listening: %v, want %v", script.IndexOnly, c.deferred)
				}
			}

			// Opening must not fail: the Go code runs before the server
			// listens, after the index it was written to follow.
			db := mustOpenOnline(t, path)
			if status := OnlineUpgrade(ctx, db); c.deferred != (status.Steps == 1) {
				t.Fatalf("after the open the upgrade is %+v, want the index left for afterwards: %v", status, c.deferred)
			}
			wantApplied(t, db, "onlinego", 3, true)
			if err := FinishOnlineUpgrade(ctx, db); err != nil {
				t.Fatalf("finish the upgrade: %v", err)
			}
			wantApplied(t, db, "onlinego", 2, true)
			got := indexSQL(t, db, "onlinego_kind")
			if (got != "") != c.index {
				t.Errorf("the finished upgrade keeps %q of the index, want it kept: %v", got, c.index)
			}

			offline, err := openSQLiteWithOptions(ctx, twin, Options{Logger: quietOnlineLog()})
			if err != nil {
				t.Fatalf("offline upgrade: %v", err)
			}
			defer offline.Close()
			want := indexSQL(t, offline, "onlinego_kind")
			if (got == "") != (want == "") || (got != "" && keptIndexShape(t, got) != keptIndexShape(t, want)) {
				t.Errorf("the index is %q after the upgrade as a server and %q after an offline one", got, want)
			}
		})
	}
}

// An online build that was interrupted after its first index is finished by
// an offline upgrade, which takes that index for the migration's own.
func TestOnlineIndexBuildIsFinishedOffline(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	Register("onlinetaken", 1, onlineTakenItems)
	path := releasedDatabase(t, `INSERT INTO onlinetaken_items(id,kind,rank,label) VALUES (1,'a',1,'x'),(2,'b',2,'y')`)
	Register("onlinetaken", 2, onlineTakenIndexes)

	db, err := openOnline(path)
	if err != nil {
		t.Fatal(err)
	}
	if !OnlineUpgrade(ctx, db).Pending() {
		t.Fatal("the upgrade left nothing for after listening")
	}
	// The builder commits each index in a turn of its own. This is the
	// database it leaves when the server stops after the first.
	first := onlineIndexOps(migration{component: "onlinetaken", version: 2, sql: onlineTakenIndexes})[0]
	if _, err := buildIndexTurn(ctx, db, SQLiteIndex{Name: first.name, DDL: first.sql}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = openSQLiteWithOptions(ctx, path, Options{Logger: quietOnlineLog()})
	if err != nil {
		t.Fatalf("finish the upgrade offline: %v", err)
	}
	defer db.Close()
	wantApplied(t, db, "onlinetaken", 2, true)
	if got := indexSQL(t, db, "onlinetaken_kind"); !strings.Contains(got, "(kind, rank)") {
		t.Errorf("onlinetaken_kind is %q", got)
	}
	if got := indexSQL(t, db, "onlinetaken_rank"); !strings.Contains(got, "WHERE rank>0") {
		t.Errorf("onlinetaken_rank is %q", got)
	}
}

// An index-only migration fails after the server listens: an index that is
// not its own took one of its names after the open admitted it.
func TestOnlineIndexMigrationThatFailsAfterListening(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	Register("onlineidx", 1, `CREATE TABLE onlineidx_items(id INTEGER PRIMARY KEY, kind TEXT NOT NULL, rank INTEGER NOT NULL, label TEXT NOT NULL);`)
	Register("onlineidxdep", 1, `CREATE TABLE onlineidxdep_notes(id INTEGER PRIMARY KEY, item INTEGER NOT NULL, note TEXT NOT NULL);`)
	RegisterAfter("onlineidxdep", "onlineidx")
	Register("onlineidxfree", 1, `CREATE TABLE onlineidxfree_things(id INTEGER PRIMARY KEY, name TEXT NOT NULL);`)
	path := releasedDatabase(t, `
		INSERT INTO onlineidx_items(id,kind,rank,label) VALUES (1,'a',1,'x'),(2,'b',2,'y'),(3,'a',3,'z');
		INSERT INTO onlineidxdep_notes(id,item,note) VALUES (1,1,'one'),(2,3,'three');
		INSERT INTO onlineidxfree_things(id,name) VALUES (1,'this'),(2,'that');`)
	Register("onlineidx", 2, `
		CREATE INDEX onlineidx_kind ON onlineidx_items(kind, rank);
		CREATE INDEX onlineidx_rank ON onlineidx_items(rank) WHERE rank>0;`)
	// Registered after onlineidx, so it waits for onlineidx/2.
	Register("onlineidxdep", 2, `CREATE INDEX onlineidxdep_item ON onlineidxdep_notes(item);`)
	// Nothing to do with either.
	Register("onlineidxfree", 2, `CREATE INDEX onlineidxfree_name ON onlineidxfree_things(name);`)

	db := mustOpenOnline(t, path)
	if status := OnlineUpgrade(ctx, db); status.Steps != 3 || status.Done != 0 {
		t.Fatalf("after the open the upgrade is %+v, want three steps left", status)
	}
	const rows = `SELECT group_concat(id||kind||rank||label, ',') FROM (SELECT * FROM onlineidx_items ORDER BY id)`
	var before string
	if err := db.QueryRowContext(ctx, rows).Scan(&before); err != nil {
		t.Fatal(err)
	}
	// The server listens. Something takes the name of the migration's second
	// index for an index on another column.
	if _, err := db.ExecContext(ctx, `CREATE INDEX onlineidx_rank ON onlineidx_items(label)`); err != nil {
		t.Fatal(err)
	}
	p := onlineUpgradeOf(ctx, db)
	step := p.stepFor(migration{component: "onlineidx", version: 2})
	if step == nil || step.kind != onlineIndexes {
		t.Fatalf("onlineidx/2 was not deferred as an index build: %+v", step)
	}
	key := stepWorkKey(step)
	w := onlineWorkOf(db)
	retry := func() (failures int, at time.Time) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.failed[key], w.retryAt[key]
	}
	const cause = "index onlineidx_rank already exists and is not the index this migration creates"
	failed := func(n int) {
		t.Helper()
		// It is not recorded, so nothing reads what it builds.
		wantApplied(t, db, "onlineidx", 2, false)
		if !begun(t, db, "onlineidx", 2) {
			t.Error("the failed migration is no longer marked as begun; a restart would not continue it")
		}
		// None of its statements ran beside the index that is not its own.
		if got := indexSQL(t, db, "onlineidx_kind"); got != "" {
			t.Errorf("the failed migration built its first index: %s", got)
		}
		if got := indexSQL(t, db, "onlineidx_rank"); !strings.Contains(got, "(label)") {
			t.Errorf("the index that took the name is now %q", got)
		}
		var after string
		if err := db.QueryRowContext(ctx, rows).Scan(&after); err != nil || after != before {
			t.Errorf("the table changed: %q, was %q (%v)", after, before, err)
		}
		// The migration that waits for it did not run on top of it.
		wantApplied(t, db, "onlineidxdep", 2, false)
		if got := indexSQL(t, db, "onlineidxdep_item"); got != "" {
			t.Errorf("the migration that waits for the failed one built %s", got)
		}
		// The one that never depended on it is finished and stays so.
		wantApplied(t, db, "onlineidxfree", 2, true)
		if got := indexSQL(t, db, "onlineidxfree_name"); got == "" {
			t.Error("the migration that does not depend on the failed one was not built")
		}
		status := OnlineUpgrade(ctx, db)
		if status.Steps != 3 || status.Done != 1 || !status.Pending() {
			t.Errorf("the upgrade is %+v, want one of three steps done", status)
		}
		wantFailed(t, db, "onlineidx/2: "+cause)
		// It is never given up.
		if !OnlineIndexPending(ctx, db) {
			t.Error("the failed index build is no longer pending")
		}
		if failures, _ := retry(); failures != n {
			t.Errorf("%d failures in a row are counted, want %d", failures, n)
		}
	}

	// The server's queue takes what the upgrade left. Time stands still, so
	// the failed build is not due again; the migration that does not depend
	// on it is built and recorded in turns of its own.
	if !resumeOnlineSources(ctx, db, func(name string, err error) { t.Errorf("resume %s: %v", name, err) }) {
		t.Fatal("the upgrade was not resumed")
	}
	start := time.Now()
	var reported error
	for {
		ran, err := onlineTurn(db, start)
		if ran == "" {
			break
		}
		if err != nil {
			if ran != key || reported != nil {
				t.Fatalf("%s reported %v", ran, err)
			}
			reported = err
		}
	}
	end := time.Now()
	if reported == nil || !strings.Contains(reported.Error(), "onlineidx/2") || !strings.Contains(reported.Error(), cause) {
		t.Fatalf("the index build reported %v", reported)
	}
	if errors.Is(reported, ErrWriteGateBusy) || errors.Is(reported, context.Canceled) {
		t.Fatalf("the failure reads as an interruption, which the server does not report: %v", reported)
	}
	failed(1)
	_, at := retry()
	if wait := onlineRetryDelay(1); at.Sub(start) < wait || at.Sub(end) > wait {
		t.Errorf("the next build is due %s after the failure, want %s", at.Sub(end), wait)
	}
	// Every further failure doubles the wait, up to a minute. The build is
	// not due a moment before its wait is over and is due then.
	for n := 2; n <= 9; n++ {
		_, at := retry()
		if ran, _ := onlineTurn(db, at.Add(-time.Nanosecond)); ran != "" {
			t.Fatalf("%q ran before the wait after %d failures was over", ran, n-1)
		}
		start := time.Now()
		ran, err := onlineTurn(db, at)
		end := time.Now()
		if ran != key || err == nil || !strings.Contains(err.Error(), cause) {
			t.Fatalf("attempt %d ran %q and reported %v", n, ran, err)
		}
		failed(n)
		_, next := retry()
		if wait := onlineRetryDelay(n); next.Sub(start) < wait || next.Sub(end) > wait {
			t.Errorf("after %d failures the next build is due %s later, want %s", n, next.Sub(end), wait)
		}
	}

	// The name is free again. The next build finishes the migration, and the
	// one that waited for it follows.
	if _, err := db.ExecContext(ctx, `DROP INDEX onlineidx_rank`); err != nil {
		t.Fatal(err)
	}
	if err := FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatalf("finish the upgrade: %v", err)
	}
	for _, component := range []string{"onlineidx", "onlineidxdep", "onlineidxfree"} {
		wantApplied(t, db, component, 2, true)
		if begun(t, db, component, 2) {
			t.Errorf("%s/2 is finished and still marked as begun", component)
		}
	}
	if got := indexSQL(t, db, "onlineidx_kind"); !strings.Contains(got, "(kind, rank)") {
		t.Errorf("onlineidx_kind is %q", got)
	}
	if got := indexSQL(t, db, "onlineidx_rank"); !strings.Contains(got, "WHERE rank>0") {
		t.Errorf("onlineidx_rank is %q", got)
	}
	if got := indexSQL(t, db, "onlineidxdep_item"); got == "" {
		t.Error("the migration that waited was not built")
	}
	if status := OnlineUpgrade(ctx, db); status.Pending() || status.Done != 3 || len(status.Failed) != 0 {
		t.Errorf("the finished upgrade is %+v", status)
	}
	if OnlineIndexPending(ctx, db) {
		t.Error("an index is still pending after the upgrade finished")
	}
}

// The indexes of a migration are built and the receipt cannot be written.
// The migration is not recorded, and is once the receipt can be.
func TestOnlineIndexMigrationWhoseReceiptFails(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	Register("onlinereceipt", 1, `CREATE TABLE onlinereceipt_items(id INTEGER PRIMARY KEY, kind TEXT NOT NULL);`)
	path := releasedDatabase(t, `INSERT INTO onlinereceipt_items(id,kind) VALUES (1,'a'),(2,'b')`)
	Register("onlinereceipt", 2, `CREATE INDEX onlinereceipt_kind ON onlinereceipt_items(kind);`)

	db := mustOpenOnline(t, path)
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER onlinereceipt_refuse BEFORE INSERT ON schema_migrations
		WHEN NEW.component='onlinereceipt' BEGIN SELECT RAISE(ABORT,'no receipt today'); END`); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		err := FinishOnlineUpgrade(ctx, db)
		if err == nil || !strings.Contains(err.Error(), "onlinereceipt/2") || !strings.Contains(err.Error(), "no receipt today") {
			t.Fatalf("attempt %d reported %v", attempt, err)
		}
		// The index is there and nothing may rely on the migration yet.
		if got := indexSQL(t, db, "onlinereceipt_kind"); got == "" {
			t.Fatal("the index was not built")
		}
		wantApplied(t, db, "onlinereceipt", 2, false)
		if !begun(t, db, "onlinereceipt", 2) {
			t.Error("the migration is no longer marked as begun")
		}
		if status := OnlineUpgrade(ctx, db); !status.Pending() || len(status.Failed) != 1 ||
			!strings.HasPrefix(status.Failed[0], "onlinereceipt/2: ") || !strings.Contains(status.Failed[0], "no receipt today") {
			t.Errorf("the upgrade is %+v", status)
		}
	}
	if _, err := db.ExecContext(ctx, `DROP TRIGGER onlinereceipt_refuse`); err != nil {
		t.Fatal(err)
	}
	if err := FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatalf("finish the upgrade: %v", err)
	}
	wantApplied(t, db, "onlinereceipt", 2, true)
	if status := OnlineUpgrade(ctx, db); status.Pending() || len(status.Failed) != 0 {
		t.Errorf("the finished upgrade is %+v", status)
	}
}

// copyInChunks is a backfill that copies a table two rows a chunk. Its
// first chunk creates the table it fills. While fails is set, a chunk writes
// a row and then fails.
func copyInChunks(from, to string, fails *atomic.Bool) func(context.Context, *sql.Tx, string) (string, bool, error) {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			_, err := tx.ExecContext(ctx, `CREATE TABLE `+to+`(id INTEGER PRIMARY KEY, label TEXT NOT NULL)`)
			return "0", false, err
		}
		after, err := strconv.Atoi(cursor)
		if err != nil {
			return "", false, err
		}
		if fails != nil && fails.Load() {
			if _, err := tx.ExecContext(ctx, `INSERT INTO `+to+`(id,label) VALUES(-1,'half a chunk')`); err != nil {
				return "", false, err
			}
			ReportUpgradeRows(ctx, tx, from, 1, after == 0)
			return "", false, errors.New("the disk said no")
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO `+to+`(id,label) SELECT id,label FROM `+from+` WHERE id>? ORDER BY id LIMIT 2`, after)
		if err != nil {
			return "", false, err
		}
		copied, err := result.RowsAffected()
		if err != nil || copied == 0 {
			return cursor, err == nil, err
		}
		ReportUpgradeRows(ctx, tx, from, copied, after == 0)
		var last int
		if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM `+to).Scan(&last); err != nil {
			return "", false, err
		}
		return strconv.Itoa(last), false, nil
	}
}

// A backfill fails after the server listens, and then a migration that was
// held behind it does.
func TestOnlineBackfillThatFailsAfterListening(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	var fillFails, lastFails atomic.Bool
	Register("onlinefill", 1, `CREATE TABLE onlinefill_items(id INTEGER PRIMARY KEY, label TEXT NOT NULL);`)
	Register("onlineside", 1, `CREATE TABLE onlineside_items(id INTEGER PRIMARY KEY, label TEXT NOT NULL);`)
	path := releasedDatabase(t, `
		INSERT INTO onlinefill_items(id,label) VALUES (1,'a'),(2,'b'),(3,'c'),(4,'d'),(5,'e');
		INSERT INTO onlineside_items(id,label) VALUES (1,'v'),(2,'w'),(3,'x'),(4,'y'),(5,'z');`)
	Register("onlinefill", 2, "")
	RegisterSQLiteChunks("onlinefill", 2, copyInChunks("onlinefill_items", "onlinefill_copies", &fillFails))
	// Held behind the backfill. It notes how much of the copy it found.
	Register("onlinefill", 3, `CREATE TABLE onlinefill_after(copies INTEGER NOT NULL);
		INSERT INTO onlinefill_after(copies) SELECT COUNT(*) FROM onlinefill_copies;`)
	Register("onlinefill", 4, "")
	RegisterSQLiteApply("onlinefill", 4, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE onlinefill_last(id INTEGER PRIMARY KEY)`); err != nil {
			return err
		}
		if lastFails.Load() {
			return errors.New("the switch is off")
		}
		return nil
	})
	// A backfill of another component, which waits for none of them.
	Register("onlineside", 2, "")
	RegisterSQLiteChunks("onlineside", 2, copyInChunks("onlineside_items", "onlineside_copies", nil))

	db := mustOpenOnline(t, path)
	if status := OnlineUpgrade(ctx, db); status.Steps != 4 || status.Done != 0 {
		t.Fatalf("after the open the upgrade is %+v, want four steps left", status)
	}
	// The first chunk of each backfill installed its table and nothing else.
	for _, table := range []string{"onlinefill_copies", "onlineside_copies"} {
		if !tableExists(t, db, table) || onlineCount(t, db, `SELECT COUNT(*) FROM `+table) != 0 {
			t.Fatalf("%s is not an empty table after the open", table)
		}
	}
	p := onlineUpgradeOf(ctx, db)
	fill := p.stepFor(migration{component: "onlinefill", version: 2})
	if fill == nil || fill.kind != onlineBackfill {
		t.Fatalf("onlinefill/2 was not deferred as a backfill: %+v", fill)
	}
	fillKey := stepWorkKey(fill)
	w := onlineWorkOf(db)
	queued := func() (failures int, at time.Time, units []string) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.failed[fillKey], w.retryAt[fillKey], slices.Sorted(maps.Keys(w.steps))
	}

	// The server listens and its loop takes what the upgrade left.
	fillFails.Store(true)
	if !resumeOnlineSources(ctx, db, func(name string, err error) { t.Errorf("resume %s: %v", name, err) }) {
		t.Fatal("the upgrade was not resumed")
	}
	start := time.Now()
	key, err := onlineTurn(db, start)
	end := time.Now()
	if key != fillKey || err == nil || !strings.Contains(err.Error(), "onlinefill/2") || !strings.Contains(err.Error(), "the disk said no") {
		t.Fatalf("the first turn ran %q and reported %v", key, err)
	}
	if got := OnlineUpgrade(ctx, db).Step.Progress; got != nil {
		t.Fatalf("reported progress for a rolled-back chunk: %+v", got)
	}
	failures, at, _ := queued()
	if wait := onlineRetryDelay(1); failures != 1 || at.Sub(start) < wait || at.Sub(end) > wait {
		t.Fatalf("after one failure the backfill has %d failures and is due %s later, want %s", failures, at.Sub(end), wait)
	}
	// Time stands still, so the failed backfill is not due. The backfill
	// that does not depend on it takes its turns and finishes.
	turns := 0
	for {
		key, err := onlineTurn(db, start)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if key == "" {
			break
		}
		if key == fillKey {
			t.Fatal("the failed backfill ran before its wait was over")
		}
		if turns == 0 {
			got := OnlineUpgrade(ctx, db).Step.Progress
			if got == nil || got.Chunks != 1 || got.RowsDone != 2 || got.SinceOpen {
				t.Fatalf("first committed backfill chunk reported %+v, want two rows in one chunk", got)
			}
		}
		turns++
	}
	if turns < 3 {
		t.Errorf("the other backfill finished in %d turns; it did not run in chunks", turns)
	}
	failedFill := func(n int) {
		t.Helper()
		// Its own failures alone count; the turns of the other backfill did
		// not start the count again.
		failures, _, units := queued()
		if failures != n {
			t.Errorf("%d failures in a row are counted for the backfill, want %d", failures, n)
		}
		// It is still queued, and what waits for it never was.
		if !slices.Equal(units, []string{fillKey}) {
			t.Errorf("queued are %q, want only the failed backfill", units)
		}
		// It is not recorded, and the turn that failed left nothing.
		wantApplied(t, db, "onlinefill", 2, false)
		if got := onlineCount(t, db, `SELECT COUNT(*) FROM onlinefill_copies`); got != 0 {
			t.Errorf("the failed chunk left %d rows", got)
		}
		var cursor string
		if err := db.QueryRowContext(ctx, `SELECT cursor FROM schema_migration_progress WHERE component='onlinefill' AND version=2`).Scan(&cursor); err != nil || cursor != "0" {
			t.Errorf("the cursor of the failed backfill is %q (%v), want the one from before the failed chunk", cursor, err)
		}
		// The migrations held behind it did not run on top of it.
		wantApplied(t, db, "onlinefill", 3, false)
		wantApplied(t, db, "onlinefill", 4, false)
		for _, table := range []string{"onlinefill_after", "onlinefill_last"} {
			if tableExists(t, db, table) {
				t.Errorf("%s was created by a migration that waits for the failed backfill", table)
			}
		}
		// The backfill that never depended on it is finished and stays so.
		wantApplied(t, db, "onlineside", 2, true)
		if got := onlineCount(t, db, `SELECT COUNT(*) FROM onlineside_copies`); got != 5 {
			t.Errorf("the other backfill copied %d of 5 rows", got)
		}
		status := OnlineUpgrade(ctx, db)
		if status.Steps != 4 || status.Done != 1 || !status.Pending() {
			t.Errorf("the upgrade is %+v, want one of four steps done", status)
		}
		wantFailed(t, db, "onlinefill/2: the disk said no")
	}
	failedFill(1)
	// Every further failure doubles the wait, up to a minute. The backfill
	// is not due a moment before its wait is over and is due then.
	for n := 2; n <= 9; n++ {
		_, at, _ := queued()
		if key, _ := onlineTurn(db, at.Add(-time.Nanosecond)); key != "" {
			t.Fatalf("%q ran before the wait after %d failures was over", key, n-1)
		}
		start := time.Now()
		key, err := onlineTurn(db, at)
		end := time.Now()
		if key != fillKey || err == nil {
			t.Fatalf("attempt %d ran %q and reported %v", n, key, err)
		}
		failedFill(n)
		_, next, _ := queued()
		if wait := onlineRetryDelay(n); next.Sub(start) < wait || next.Sub(end) > wait {
			t.Errorf("after %d failures the backfill is due %s later, want %s", n, next.Sub(end), wait)
		}
	}

	// The backfill works again and the last migration behind it fails.
	fillFails.Store(false)
	lastFails.Store(true)
	err = FinishOnlineUpgrade(ctx, db)
	if err == nil || !strings.Contains(err.Error(), "onlinefill/4") || !strings.Contains(err.Error(), "the switch is off") {
		t.Fatalf("the upgrade reported %v", err)
	}
	// What finished before the failure is recorded and stays.
	wantApplied(t, db, "onlinefill", 2, true)
	wantApplied(t, db, "onlinefill", 3, true)
	wantApplied(t, db, "onlineside", 2, true)
	if got := onlineCount(t, db, `SELECT COUNT(*) FROM onlinefill_copies WHERE id>0`); got != 5 {
		t.Errorf("the backfill copied %d of 5 rows", got)
	}
	// The migration behind the backfill ran once the copy was complete.
	if got := onlineCount(t, db, `SELECT copies FROM onlinefill_after`); got != 5 {
		t.Errorf("the migration held behind the backfill ran when %d of 5 rows were copied", got)
	}
	// The failed one is not recorded and left nothing.
	wantApplied(t, db, "onlinefill", 4, false)
	if tableExists(t, db, "onlinefill_last") {
		t.Error("the failed migration left its table")
	}
	if !begun(t, db, "onlinefill", 4) {
		t.Error("the failed migration is no longer marked as begun")
	}
	if status := OnlineUpgrade(ctx, db); status.Steps != 4 || status.Done != 3 || !status.Pending() {
		t.Errorf("the upgrade is %+v, want three of four steps done", status)
	}
	wantFailed(t, db, "onlinefill/4: the switch is off")

	lastFails.Store(false)
	if err := FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatalf("finish the upgrade: %v", err)
	}
	wantApplied(t, db, "onlinefill", 4, true)
	if !tableExists(t, db, "onlinefill_last") {
		t.Error("the last migration did not create its table")
	}
	if status := OnlineUpgrade(ctx, db); status.Pending() || status.Done != 4 || len(status.Failed) != 0 {
		t.Errorf("the finished upgrade is %+v", status)
	}
	if got := onlineCount(t, db, `SELECT COUNT(*) FROM schema_migration_progress`); got != 0 {
		t.Errorf("the finished upgrade left %d cursors behind", got)
	}
	for _, backfill := range OnlineBackfills(ctx, db) {
		if !backfill.Finished || backfill.Chunks < 3 {
			t.Errorf("%s: finished %v in %d chunks", backfill.Migration, backfill.Finished, backfill.Chunks)
		}
	}
}

// An index-only migration whose index a later index-only migration of the
// same component replaces is built after listening too: the replacement's
// step waits for it, so the later DROP INDEX still finds the index there.
func TestOnlineIndexMigrationBeforeItsReplacementIsBuiltAfterListening(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	Register("onlinereplace", 1, `CREATE TABLE onlinereplace_items(id INTEGER PRIMARY KEY, kind TEXT NOT NULL, rank INTEGER NOT NULL);`)
	const seed = `INSERT INTO onlinereplace_items(id,kind,rank) VALUES (1,'a',1),(2,'b',2)`
	path, twin := releasedDatabase(t, seed), releasedDatabase(t, seed)
	Register("onlinereplace", 2, `CREATE INDEX onlinereplace_kind ON onlinereplace_items(kind);`)
	Register("onlinereplace", 3, `DROP INDEX onlinereplace_kind; CREATE INDEX onlinereplace_kind_rank ON onlinereplace_items(kind, rank);`)

	since := KnownMigrations()
	since["onlinereplace"] = 1
	for _, script := range MigrationScripts(since) {
		if script.Component == "onlinereplace" && script.Version > 1 && !script.IndexOnly {
			t.Errorf("MigrationScripts has onlinereplace/%d as applied before listening", script.Version)
		}
	}

	db := mustOpenOnline(t, path)
	if status := OnlineUpgrade(ctx, db); status.Steps != 2 || status.Done != 0 {
		t.Fatalf("after the open the upgrade is %+v, want both migrations left for afterwards", status)
	}
	wantApplied(t, db, "onlinereplace", 2, false)
	wantApplied(t, db, "onlinereplace", 3, false)
	if err := FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatalf("finish the upgrade: %v", err)
	}
	wantApplied(t, db, "onlinereplace", 2, true)
	wantApplied(t, db, "onlinereplace", 3, true)
	if got := indexSQL(t, db, "onlinereplace_kind"); got != "" {
		t.Errorf("the replaced index is still there: %s", got)
	}
	got := indexSQL(t, db, "onlinereplace_kind_rank")
	if !strings.Contains(got, "(kind, rank)") {
		t.Errorf("the replacement is %q", got)
	}

	offline, err := openSQLiteWithOptions(ctx, twin, Options{Logger: quietOnlineLog()})
	if err != nil {
		t.Fatalf("offline upgrade: %v", err)
	}
	defer offline.Close()
	if want := indexSQL(t, offline, "onlinereplace_kind_rank"); keptIndexShape(t, got) != keptIndexShape(t, want) {
		t.Errorf("the replacement is %q after the upgrade as a server and %q after an offline one", got, want)
	}
	if left := indexSQL(t, offline, "onlinereplace_kind"); left != "" {
		t.Errorf("the offline upgrade kept the replaced index: %s", left)
	}
}
