package store

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The WAL budget measures the WAL that SQLite writes: the file the
// connection opened, as SQLite names it, plus "-wal". Opened through a
// relative or a symbolically linked directory, the name SQLite reports
// differs from the one the caller gave, and a measure of any other name
// reads an absent file as an empty WAL.
func TestWALMeasuredWhereSQLiteWritesIt(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	for _, dir := range []string{"relative", "linked"} {
		if err := os.Mkdir(filepath.Join(parent, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dirs := map[string]func(t *testing.T) string{
		"relative directory": func(t *testing.T) string {
			t.Chdir(parent)
			return "relative"
		},
		"symbolically linked directory": func(t *testing.T) string {
			link := filepath.Join(parent, "link")
			if err := os.Symlink(filepath.Join(parent, "linked"), link); err != nil {
				// Windows lets only an administrator, or developer mode,
				// make one; the relative directory runs everywhere.
				t.Skipf("no symbolic link here: %v", err)
			}
			return link
		},
	}
	for name, dir := range dirs {
		t.Run(name, func(t *testing.T) {
			db, err := Open(ctx, dir(t))
			if err != nil {
				t.Fatal(err)
			}
			gate := gateOfDB(ctx, db)
			t.Cleanup(func() {
				db.Close()
				awaitReclaimerExit(gate)
			})
			if gate == nil {
				t.Fatal("database file has no writer gate")
			}
			if _, err := db.ExecContext(ctx, `CREATE TABLE wal_named(v BLOB NOT NULL)`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO wal_named(v) VALUES (zeroblob(65536))`); err != nil {
				t.Fatal(err)
			}
			file, err := sqlitePath(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			if want := file + "-wal"; gate.walPath() != want {
				t.Fatalf("the gate measures the WAL %q; SQLite opened %q and writes %q", gate.walPath(), file, want)
			}
			size, err := gate.walSize()
			if err != nil {
				t.Fatalf("the WAL %q is not measured: %v", gate.walPath(), err)
			}
			if size <= 0 {
				t.Fatalf("the WAL %q measures %d bytes after a 64 KiB write", gate.walPath(), size)
			}
			if got, err := WALSize(ctx, db); err != nil || got != size {
				t.Fatalf("WALSize = %d, %v; the gate measures %d bytes of %q", got, err, size, gate.walPath())
			}
		})
	}
}

// A WAL that is there and cannot be measured is an error, never 0 bytes.
// Only a WAL that is not there is.
func TestWALMeasureErrorIsNotEmpty(t *testing.T) {
	dir := t.TempDir()
	if size, err := measureWAL(filepath.Join(dir, "ether.db-wal")); err != nil || size != 0 {
		t.Fatalf("a WAL that is not there measures %d, %v; want 0 bytes", size, err)
	}
	// A name that cannot be opened at all, as the gate once built on
	// Windows from file:///D:/… (a UNC name with an empty host).
	bad := filepath.Join(dir, "ether.db\x00-wal")
	if size, err := measureWAL(bad); err == nil {
		t.Fatalf("a WAL that cannot be opened measures %d bytes and no error", size)
	}
	var g writeGate
	if size, err := g.walSize(); err == nil {
		t.Fatalf("a gate with no WAL name measures %d bytes and no error", size)
	}
}

// A WAL that cannot be measured counts as over its budget: each chunk that
// leaves it so holds the next until the reclaimer has truncated it, and the
// truncate is what tells the gate that it is empty. The WAL never grows by
// more than a chunk.
//
// Every measure of the gate fails as it did on Windows, where the name was
// a network name with an empty host. The failure goes in at the measure,
// not as a bad name in the gate: every connection that opens the file names
// the WAL again (openedFile), and the pool opens one whenever a chunk and
// the reclaimer want one each.
func TestUnmeasuredWALHoldsChunksUntilTruncated(t *testing.T) {
	ctx := context.Background()
	db, gate, _ := openHoldDB(t)
	real := gate.walPath()
	unmeasurable := func(wal string) (int64, error) { return measureWAL(wal + "\x00") }
	gate.walMeasure.Store(&unmeasurable)
	var pageSize int64
	if err := db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	var largest int64
	for i := 1; i <= 4; i++ {
		if err := holdChunk(ctx, db); err != nil {
			t.Fatal(err)
		}
		if n := holdCount(gate); n != i {
			t.Fatalf("chunk %d left a WAL that cannot be measured, and %d holds have begun, not %d", i, n, i)
		}
		size, err := measureWAL(real)
		if err != nil {
			t.Fatal(err)
		}
		largest = max(largest, size)
	}
	// One chunk writes 32 rows of 3000 bytes, a page each, and a few more
	// pages for the table's interior.
	if bound := 48 * (pageSize + 24); largest > bound {
		t.Fatalf("the WAL %s reached %d bytes, more than one chunk (%d)", real, largest, bound)
	}
}

// The gate of a file is named after the file the DSN opens, as SQLite
// reads a file: URI. On Windows an absolute name is file:///D:/…, whose
// path is D:/…, not /D:/… (which Windows reads as \\\D:\…, a network name).
func TestSQLiteURIPath(t *testing.T) {
	for _, c := range []struct {
		dsn, want string
		windows   bool
	}{
		{"file:///D:/a/_temp/x/ether.db?mode=rw&cache=private", "D:/a/_temp/x/ether.db", true},
		{"file:///d:/a%20b/ether.db", "d:/a b/ether.db", true},
		{"file://localhost/C:/data/ether.db", "C:/data/ether.db", true},
		{"file:/C:/data/ether.db", "C:/data/ether.db", true},
		{"file:data/ether.db", "data/ether.db", true},
		{"file:///D:/a/ether.db", "/D:/a/ether.db", false},
		{"file:///tmp/a%23b/ether.db?mode=ro", "/tmp/a#b/ether.db", false},
		{"file://localhost/tmp/ether.db", "/tmp/ether.db", false},
		{"file:data/ether.db", "data/ether.db", false},
		{"/tmp/ether.db", "/tmp/ether.db", false},
	} {
		if got, _, _ := sqliteURIPath(c.dsn, c.windows); got != c.want {
			t.Errorf("sqliteURIPath(%q, windows=%v) = %q, want %q", c.dsn, c.windows, got, c.want)
		}
	}
	// Here, on whatever this runs on: the gate of a file opened by its
	// URI is the gate of the file.
	path := filepath.Join(t.TempDir(), "ether.db")
	if got := sqliteDSNFile(sqliteFileURI(path) + "?mode=rw"); got != path {
		t.Fatalf("the gate of %s (%s) is named %q", path, sqliteFileURI(path), got)
	}
	if got := sqliteDSNFile("file:x?mode=memory"); got != "" {
		t.Fatalf("an in-memory database is gated as %q", got)
	}
	if runtime.GOOS == "windows" && gateFor(sqliteFileURI(path)) != gateFor(path) {
		t.Fatal("a file opened by name and by URI has two gates")
	}
}
