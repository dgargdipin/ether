package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func captureTestTables() []*moveTable {
	return []*moveTable{
		{name: "cap_a", pkCols: []string{"id"}},
		{name: "cap_b", pkCols: []string{"k"}, uniques: [][]string{{"name"}}},
	}
}

func journalKeys(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT tbl||':'||k FROM ` + moveJournal + ` ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func schemaVersion(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var v int64
	if err := db.QueryRow(`PRAGMA schema_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// The capture changes no schema other connections see, and reaches every
// connection that writes: one checked out before it went on, the pool's
// own, and those of a second handle to the file. A connection that rebuilds
// a copied table loses its triggers on it, and the capture is lost; off, it
// records nothing.
func TestMoveCaptureReachesEveryWriterWithoutASchemaChange(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(ctx, `CREATE TABLE cap_a(id INTEGER PRIMARY KEY, v TEXT);
CREATE TABLE cap_b(k TEXT PRIMARY KEY, name TEXT UNIQUE, n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	other, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	held, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	var n int
	if err := held.QueryRowContext(ctx, `SELECT COUNT(*) FROM cap_a`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := other.QueryRowContext(ctx, `SELECT COUNT(*) FROM cap_a`).Scan(&n); err != nil {
		t.Fatal(err)
	}

	before := schemaVersion(t, db)
	if _, err := installCapture(ctx, db, captureTestTables(), nil); err != nil {
		t.Fatal(err)
	}
	if after := schemaVersion(t, db); after != before {
		t.Fatalf("installing the capture changed the schema version %d -> %d", before, after)
	}
	if _, err := held.ExecContext(ctx, `INSERT INTO cap_a VALUES (1,'held')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO cap_b VALUES ('x','first',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := other.ExecContext(ctx, `UPDATE cap_a SET id=2 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	// Replaces the row named 'first' without a DELETE trigger firing.
	if err := RunBackgroundTx(ctx, other, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO cap_b VALUES ('y','first',2)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"cap_a:1", "cap_b:'x'", "cap_a:1", "cap_a:2", "cap_b:'x'", "cap_b:'y'"}
	if got := journalKeys(t, db); len(got) != len(want) {
		t.Fatalf("journal %v, want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("journal %v, want %v", got, want)
			}
		}
	}
	if err := captureIntact(ctx, db, captureTestTables()); err != nil {
		t.Fatal(err)
	}
	if installed, err := MoveCaptureInstalled(ctx, other); err != nil || !installed {
		t.Fatalf("second handle sees no capture: %v %v", installed, err)
	}

	// A rebuild of cap_a on one connection drops that connection's triggers.
	if err := RunBackgroundTx(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE cap_a_new(id INTEGER PRIMARY KEY, v TEXT);
INSERT INTO cap_a_new SELECT * FROM cap_a; DROP TABLE cap_a; ALTER TABLE cap_a_new RENAME TO cap_a`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := captureIntact(ctx, db, captureTestTables()); !errors.Is(err, ErrMoveCaptureLost) {
		t.Fatalf("after a rebuild: %v, want ErrMoveCaptureLost", err)
	}
	var marked int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+moveCaptureTable).Scan(&marked); err != nil || marked != 0 {
		t.Fatalf("a lost capture kept its record: %d %v", marked, err)
	}

	if err := RemoveMoveCapture(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := held.ExecContext(ctx, `INSERT INTO cap_a VALUES (9,'off')`); err != nil {
		t.Fatal(err)
	}
	if _, err := other.ExecContext(ctx, `DELETE FROM cap_b`); err != nil {
		t.Fatal(err)
	}
	if got := journalKeys(t, db); len(got) != 0 {
		t.Fatalf("journal after the capture went off: %v", got)
	}
	var temp int
	if err := held.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_temp_master WHERE type='trigger' AND name LIKE 'ether\_move\_%' ESCAPE '\'`).Scan(&temp); err != nil || temp != 0 {
		t.Fatalf("connection kept %d capture triggers (%v)", temp, err)
	}
}

func TestMoveCaptureUpgradeRemovesLegacyTriggers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	legacy, err := Open(WithMigrationCeiling(ctx, map[string]int{"online_move_capture": 0}), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { legacy.Close() })
	if _, err := legacy.ExecContext(ctx, `CREATE TABLE cap_a(id INTEGER PRIMARY KEY, v TEXT);
CREATE TABLE ether_move_journal(seq INTEGER PRIMARY KEY AUTOINCREMENT, tbl TEXT NOT NULL, k TEXT NOT NULL);
CREATE TRIGGER ether_move_i_cap_a AFTER INSERT ON cap_a BEGIN
 INSERT INTO ether_move_journal(tbl,k) VALUES('cap_a',quote(NEW.id));
END;
INSERT INTO cap_a VALUES(1,'before upgrade');`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(ctx, `INSERT INTO cap_a VALUES(2,'after upgrade')`); err != nil {
		t.Fatal(err)
	}
	if got := journalKeys(t, db); len(got) != 0 {
		t.Fatalf("journal after upgrading legacy capture: %v", got)
	}
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM cap_a`).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("copied table has %d rows after upgrade: %v", rows, err)
	}
}

// A server that stops during a move opens SQLite with the capture on
// before anything writes.
func TestMoveCaptureComesBackOnWithTheDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE cap_a(id INTEGER PRIMARY KEY, v TEXT);
CREATE TABLE cap_b(k TEXT PRIMARY KEY, name TEXT UNIQUE, n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := installCapture(ctx, db, captureTestTables(), nil); err != nil {
		t.Fatal(err)
	}
	gate := gateOfDB(ctx, db)
	db.Close()
	// The process stops: the gate it shared goes with it.
	gate.capture.Store(nil)

	db, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := captureIntact(ctx, db, captureTestTables()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO cap_a VALUES (5,'after')`); err != nil {
		t.Fatal(err)
	}
	if got := journalKeys(t, db); len(got) != 1 || got[0] != "cap_a:5" {
		t.Fatalf("journal after the restart: %v", got)
	}
}

// Legacy capture must be disabled before clients write. Its old journal
// drains only after listening, including when a restart interrupts cleanup.
func TestMoveCaptureLegacyJournalResumesAfterListening(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	legacy, err := Open(WithMigrationCeiling(ctx, map[string]int{"online_move_capture": 0}), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { legacy.Close() })
	if _, err := legacy.ExecContext(ctx, `CREATE TABLE cap_a(id INTEGER PRIMARY KEY);
CREATE TABLE ether_move_journal(seq INTEGER PRIMARY KEY AUTOINCREMENT, tbl TEXT NOT NULL, k TEXT NOT NULL);
CREATE TRIGGER ether_move_i_cap_a AFTER INSERT ON cap_a BEGIN
 INSERT INTO ether_move_journal(tbl,k) VALUES('cap_a',quote(NEW.id));
END;
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<700)
INSERT INTO cap_a SELECT i FROM n;`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ether.db")
	db := mustOpenOnline(t, path)
	write := func(id int) {
		t.Helper()
		if _, err := db.ExecContext(ctx, "INSERT INTO cap_a VALUES(?)", id); err != nil {
			t.Fatal(err)
		}
	}
	write(701)
	if err := RemoveMoveCapture(ctx, db); err != nil {
		t.Fatal(err)
	}
	if n := len(journalKeys(t, db)); n != 700 {
		t.Fatalf("before serving, journal has %d entries, want the original 700", n)
	}
	resumeOnline(t, db)
	for len(journalKeys(t, db)) == 700 {
		if key, err := onlineTurn(db, time.Now()); err != nil || key == "" {
			t.Fatalf("first drain turn %q: %v", key, err)
		}
	}
	remaining := len(journalKeys(t, db))
	if remaining < 700-256 {
		t.Fatalf("first turn left %d journal entries, drained more than one batch", remaining)
	}
	wantApplied(t, db, "online_move_capture", 1, false)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = mustOpenOnline(t, path)
	write(702)
	if n := len(journalKeys(t, db)); n != remaining {
		t.Fatalf("restart changed journal size from %d to %d", remaining, n)
	}
	resumeOnline(t, db)
	drainOnline(t, db, nil)
	wantApplied(t, db, "online_move_capture", 1, true)
	if n := len(journalKeys(t, db)); n != 0 {
		t.Fatalf("cleanup left %d journal entries", n)
	}
	if n := onlineCount(t, db, "SELECT COUNT(*) FROM cap_a"); n != 702 {
		t.Fatalf("got %d client writes, want 702", n)
	}
}
