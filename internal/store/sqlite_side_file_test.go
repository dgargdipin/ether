package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A database deletes only side files whose names it made itself. What a copy
// of another database, or anything else, wrote in its list is forgotten and the
// file stays.
func TestSideFilesOfAnotherDatabaseStay(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const random = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	own := "ether.db" + sideFileMark + random
	theirs := []string{"original.db" + sideFileMark + random, "ether.db" + sideFileMark + "holiday", "ether.db" + sideFileMark + random + "2", "ether.db.pre-migrate.bak", "photos"}
	if _, err := db.Exec(`CREATE TABLE ` + sideFilesTable + `(name TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	for _, name := range append([]string{own}, theirs...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(dir, outside)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range append([]string{own, relative, outside, "ether.db"}, theirs...) {
		if _, err := db.Exec(`INSERT INTO `+sideFilesTable+`(name) VALUES(?)`, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeSideFiles(ctx, db, filepath.Join(dir, "ether.db")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, own)); !os.IsNotExist(err) {
		t.Errorf("its own side file is still there: %v", err)
	}
	for _, path := range append([]string{relative, "ether.db"}, theirs...) {
		if _, err := os.Stat(filepath.Join(dir, path)); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
	if left, err := sqliteTableExists(ctx, db, sideFilesTable); err != nil || left {
		t.Errorf("the list is still there: %v, %v", left, err)
	}
}

// On Windows somebody else can have the file open. That fails neither the fill
// that ends nor the next one, and the file goes as soon as it can.
func TestSideFileThatCannotBeDeletedFailsNothing(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	open := func() *sql.DB {
		t.Helper()
		db, _, err := OpenWith(ctx, Options{DataDir: dir, OnlineUpgrade: true, DeferPlannerStats: true, DeferMigrationScan: true})
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	side, err := OpenSQLiteSideFile(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	held := side.path
	side.Abandon()
	activeSideFiles.Delete(held)
	// A directory that is not empty cannot be deleted either, anywhere.
	if err := os.Remove(held); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(held, "open"), 0o700); err != nil {
		t.Fatal(err)
	}
	next, err := OpenSQLiteSideFile(ctx, db)
	if err != nil {
		t.Fatalf("a new fill cannot begin: %v", err)
	}
	if next.path == held {
		t.Fatal("two fills use one file")
	}
	if err := next.Close(); err != nil {
		t.Fatalf("the fill cannot end: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(held, "open")); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	if _, err := os.Stat(held); !os.IsNotExist(err) {
		t.Errorf("the start after it was let go left it: %v", err)
	}
	if left, err := sqliteTableExists(ctx, db, sideFilesTable); err != nil || left {
		t.Errorf("its name is still there: %v, %v", left, err)
	}
}

// A side file reads the live database outside the store's pools. The end of
// such a read must reach the WAL reclaimer, or the side file's next turn waits
// for a truncate that nobody tries again. No runtime checkpointer runs here.
func TestSideFileReadsLetTheWALGo(t *testing.T) {
	ctx := context.Background()
	open := func(t *testing.T) (*SQLiteSideFile, *writeGate, string) {
		db, gate, path := openHoldDB(t)
		side, err := OpenSQLiteSideFile(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { side.Close() })
		return side, gate, path
	}
	// finish waits for a held chunk. It fails when the reclaimer has tried
	// after everything that has happened and the chunk still waits.
	finish := func(t *testing.T, gate *writeGate, chunk <-chan error) {
		t.Helper()
		for {
			select {
			case err := <-chunk:
				if err != nil {
					t.Fatal(err)
				}
				return
			default:
			}
			if held, waiting, settled := holdState(gate); held && waiting == 1 && settled {
				t.Fatal("the chunk waits for the WAL and nothing will truncate it")
			}
			runtime.Gosched()
		}
	}

	t.Run("a row before a turn", func(t *testing.T) {
		side, gate, _ := open(t)
		rows, err := side.conn.QueryContext(ctx, `SELECT id FROM live.hold_rows`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		if !rows.Next() {
			t.Fatal("no row to hold a snapshot on")
		}
		holdBehind(t, side.live, gate)
		awaitHold(t, gate, 0) // refused because of the read
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		turn := make(chan error, 1)
		go func() {
			_, err := side.Turn(ctx, func(ctx context.Context, tx *sql.Tx) (bool, error) { return true, nil })
			turn <- err
		}()
		finish(t, gate, turn)
	})
	t.Run("a statement while another chunk waits", func(t *testing.T) {
		side, gate, path := open(t)
		end := pinOutside(t, path)
		holdBehind(t, side.live, gate)
		chunk := make(chan error, 1)
		go func() { chunk <- holdChunk(ctx, side.live) }()
		awaitHold(t, gate, 1)
		end()
		if err := side.Exec(ctx, `CREATE TABLE copied AS SELECT id FROM live.hold_rows`); err != nil {
			t.Fatal(err)
		}
		finish(t, gate, chunk)
	})
}
