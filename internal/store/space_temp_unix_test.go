//go:build !windows

package store

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCompactTempDirMatchesUnixVFS(t *testing.T) {
	const childDB = "ETHER_TEST_COMPACT_DB"
	if path := os.Getenv(childDB); path != "" {
		vfsFilename := sqliteVFSTempFilename(t, path)
		check := func(want, configured string) {
			t.Helper()
			vfsDir := filepath.Dir(vfsFilename())
			planDir, err := compactTempDir(configured)
			if err != nil || planDir != want || vfsDir != want {
				t.Fatalf("planner chose %q (%v), SQLite chose %q, want %q", planDir, err, vfsDir, want)
			}
		}
		want := os.Getenv("ETHER_TEST_COMPACT_EXPECTED")
		check(want, "")
		changed := os.Getenv("ETHER_TEST_COMPACT_CHANGED")
		t.Setenv("SQLITE_TMPDIR", changed)
		t.Setenv("TMPDIR", changed)
		check(want, "")

		// SQLite's explicit directory overrides its saved environment.
		db, err := sql.Open("sqlite", sqliteFileURI(path))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`PRAGMA temp_store_directory = '` + strings.ReplaceAll(changed, "'", "''") + `'`); err != nil {
			t.Fatal(err)
		}
		var configured string
		if err := db.QueryRow(`PRAGMA temp_store_directory`).Scan(&configured); err != nil {
			t.Fatal(err)
		}
		check(changed, configured)
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dbDir, sqliteTemp, systemTemp, changed := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	notDirectory := filepath.Join(dbDir, "file")
	if err := os.WriteFile(notDirectory, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, sqlite, want string }{
		{name: "SQLite override wins", sqlite: sqliteTemp, want: sqliteTemp},
		{name: "no SQLite override", want: systemTemp},
		{name: "invalid SQLite override", sqlite: notDirectory, want: systemTemp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestCompactTempDirMatchesUnixVFS$")
			cmd.Env = append(slices.DeleteFunc(os.Environ(), func(s string) bool { return strings.HasPrefix(s, "SQLITE_TMPDIR=") }),
				"TMPDIR="+systemTemp,
				childDB+"="+filepath.Join(dbDir, tc.name+".db"),
				"ETHER_TEST_COMPACT_EXPECTED="+tc.want, "ETHER_TEST_COMPACT_CHANGED="+changed)
			if tc.sqlite != "" {
				cmd.Env = append(cmd.Env, "SQLITE_TMPDIR="+tc.sqlite)
			}
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("SQLite VFS subprocess: %v\n%s", err, output)
			}
		})
	}
}
