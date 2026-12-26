package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompactTempDirMatchesWindowsVFS(t *testing.T) {
	dbDir, tmp, temp, systemTemp := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", temp)
	t.Setenv("SystemTemp", systemTemp)
	vfsFilename := sqliteVFSTempFilename(t, filepath.Join(dbDir, "ether.db"))
	check := func(want string) {
		t.Helper()
		vfsDir := filepath.Dir(vfsFilename())
		planDir, err := compactTempDir("")
		if err != nil || !strings.EqualFold(planDir, want) || !strings.EqualFold(vfsDir, want) {
			t.Fatalf("planner chose %q (%v), SQLite chose %q, want %q", planDir, err, vfsDir, want)
		}
	}
	check(tmp)
	if err := os.Unsetenv("TMP"); err != nil {
		t.Fatal(err)
	}
	check(temp)

	missing := filepath.Join(dbDir, "missing")
	t.Setenv("TMP", missing)
	if vfsDir := filepath.Dir(vfsFilename()); !strings.EqualFold(vfsDir, missing) {
		t.Fatalf("SQLite chose %q, want missing path %q", vfsDir, missing)
	}
	if _, err := compactTempDir(""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing Windows temp path returned %v", err)
	}
}
