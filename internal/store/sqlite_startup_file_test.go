package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenPreservesDamagedSQLiteFiles(t *testing.T) {
	for _, tc := range []struct {
		name string
		main []byte
	}{
		{"overwritten", append([]byte{0x0a, 0x0d, 0xde}, make([]byte, 4093)...)},
		{"empty", []byte{}},
		{"missing", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ether.db")
			originals := map[string][]byte{
				path + "-wal":           []byte("wal"),
				path + PreMigrateSuffix: []byte("snapshot"),
			}
			if tc.main != nil {
				originals[path] = tc.main
			}
			for name, body := range originals {
				if err := os.WriteFile(name, body, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			db, err := OpenPath(context.Background(), path)
			if db != nil {
				db.Close()
			}
			if !IsCorrupt(err) {
				t.Fatalf("OpenPath error = %v, want a corruption error", err)
			}
			for name, body := range originals {
				got, err := os.ReadFile(name)
				if err != nil || !bytes.Equal(got, body) {
					t.Fatalf("%s changed: %v", name, err)
				}
			}
			if tc.main == nil {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("database created over recovery files: %v", err)
				}
			}
		})
	}
}

func TestPreMigrateMarkerSurvivesInterruptedCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := OpenPath(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	marker := path + PreMigrateSuffix + preMigrateIncomplete
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := verifyPreMigrate(ctx, db, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("verifyPreMigrate error = %v, want cancellation", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal(err)
	}
	if err := verifyPreMigrate(context.Background(), db, path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("marker remains after a successful check: %v", err)
	}
}
