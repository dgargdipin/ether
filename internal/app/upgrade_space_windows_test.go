package app

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/livestat"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/sys/windows"
)

func TestWindowsUpgradeSpaceWaitsForMappedMainFile(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL; PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
		CREATE TABLE kept(id INTEGER PRIMARY KEY); INSERT INTO kept VALUES(1);
		CREATE TABLE retired(payload BLOB); INSERT INTO retired VALUES(zeroblob(25165824)); DROP TABLE retired;`); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckpointFull(ctx, db); err != nil {
		t.Fatal(err)
	}
	before, err := livestat.Size(path)
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	file, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(file)
	mapping, err := windows.CreateFileMapping(file, nil, windows.PAGE_READONLY, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	address, err := windows.MapViewOfFile(mapping, windows.FILE_MAP_READ, 0, 0, 0)
	if err != nil {
		_ = windows.CloseHandle(mapping)
		t.Fatal(err)
	}
	unmap := sync.OnceValue(func() error {
		return errors.Join(windows.UnmapViewOfFile(address), windows.CloseHandle(mapping))
	})
	defer unmap()

	marker := path + upgradeSpaceSuffix
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, log: quietLog()}
	a.prepareUpgradeSpace(ctx, path)
	if err := a.releaseUpgradeSpace(ctx, path); err != nil {
		t.Fatal(err)
	}
	current, err := livestat.Size(path)
	if err != nil || current != before || !a.upgradeSpacePending.Load() {
		t.Fatalf("mapped file: before=%d after=%d pending=%v err=%v", before, current, a.upgradeSpacePending.Load(), err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("mapped file lost its cleanup marker: %v", err)
	}
	var logical int64
	if err := db.QueryRowContext(ctx, `SELECT page_size*page_count FROM pragma_page_size(),pragma_page_count()`).Scan(&logical); err != nil || logical >= before {
		t.Fatalf("logical VACUUM progress = %d, original file = %d, err=%v", logical, before, err)
	}
	t.Logf("mapped: logical=%d physical=%d pending=true marker=present", logical, current)

	if err := unmap(); err != nil {
		t.Fatal(err)
	}
	if err := a.releaseUpgradeSpace(ctx, path); err != nil {
		t.Fatal(err)
	}
	after, err := livestat.Size(path)
	if err != nil || before-after < 4<<20 || a.upgradeSpacePending.Load() {
		t.Fatalf("unmapped file: before=%d after=%d pending=%v err=%v", before, after, a.upgradeSpacePending.Load(), err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completed cleanup retained a marker: %v", err)
	}
	if result, err := store.QuickCheck(ctx, db); err != nil || !result.OK {
		t.Fatalf("physical shrink did not preserve integrity: %+v, %v", result, err)
	}
	t.Logf("unmapped: physical=%d pending=false marker=removed", after)
}
