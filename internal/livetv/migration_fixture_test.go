package livetv

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

const liveTVMigrationFixtureVersion = 29

var liveTVMigrationImage struct {
	mu   sync.Mutex
	data []byte
}

// liveTVMigrationFixture copies the oldest common SQLite schema. Each
// upgrade test can seed and migrate its own copy without rebuilding all
// the unrelated schemas and the first 29 Live TV migrations.
func liveTVMigrationFixture(t *testing.T) string {
	t.Helper()
	liveTVMigrationImage.mu.Lock()
	defer liveTVMigrationImage.mu.Unlock()
	if liveTVMigrationImage.data == nil {
		path := filepath.Join(t.TempDir(), "template.db")
		ctx := store.WithMigrationCeiling(context.Background(), map[string]int{"livetv": liveTVMigrationFixtureVersion})
		db, err := store.OpenPath(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		// Put committed pages in the file before taking the image.
		_, checkpointErr := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
		closeErr := db.Close()
		if checkpointErr != nil {
			t.Fatal(checkpointErr)
		}
		if closeErr != nil {
			t.Fatal(closeErr)
		}
		image, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		liveTVMigrationImage.data = image
	}
	path := filepath.Join(t.TempDir(), "ether.db")
	if err := os.WriteFile(path, liveTVMigrationImage.data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
