package catalog

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// TestSearchGateWriteSnapshot prepares the default library with this checkout's
// migrations and fixture rows. CI runs it without race instrumentation, then
// passes the resulting file to the race gate via ETHER_SEARCH_GATE_SNAPSHOT.
func TestSearchGateWriteSnapshot(t *testing.T) {
	path := os.Getenv("ETHER_SEARCH_GATE_WRITE_SNAPSHOT")
	if path == "" {
		t.Skip("needs ETHER_SEARCH_GATE_WRITE_SNAPSHOT")
	}
	if raceEnabled || os.Getenv(store.TestPostgresEnv) != "" {
		t.Fatal("prepare the search gate snapshot with SQLite and without -race")
	}
	ctx := context.Background()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return searchGateNow }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)

	lib := loadGateLibrary(t)
	start := time.Now()
	seedGateLibrary(t, c, lib)
	t.Logf("search gate: seeded %d library rows in %s without race instrumentation", len(lib), time.Since(start))
	// VACUUM INTO writes a self-contained file. Publish only a complete
	// snapshot, and keep the temporary file on the destination filesystem.
	dir, err := os.MkdirTemp(filepath.Dir(path), "search-gate-snapshot-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	tmp := filepath.Join(dir, "library.db")
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func openGateSnapshot(t testing.TB, path string) *sql.DB {
	t.Helper()
	source, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	dir, err := os.MkdirTemp("", "ether-search-gate-")
	if err != nil {
		t.Fatal(err)
	}
	gateFixture.tempDir = dir
	file, err := os.OpenFile(filepath.Join(dir, "ether.db"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(file, source)
	closeErr := file.Close()
	if copyErr != nil {
		t.Fatal(copyErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	db, _, err := store.OpenWith(context.Background(), store.Options{
		DataDir:           dir,
		DeferPlannerStats: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return db
}
