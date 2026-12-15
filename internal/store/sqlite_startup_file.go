package store

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// checkSQLiteStartupFile runs before this startup opens a SQLite connection.
// The server holds the data directory instance lock throughout startup.
func checkSQLiteStartupFile(path string) (newDB bool, err error) {
	f, err := os.Open(path)
	if err == nil {
		defer f.Close()
		var header [100]byte
		n, err := io.ReadFull(f, header[:])
		switch {
		case err == nil && string(header[:16]) == "SQLite format 3\x00":
			return false, nil
		case errors.Is(err, io.EOF) && n == 0:
			// Older startups can leave an empty placeholder before installing
			// the initial database image. Check for recovery files below.
		case err == nil || errors.Is(err, io.ErrUnexpectedEOF):
			return false, fmt.Errorf("database file is not a database: %s has an invalid SQLite header", path)
		default:
			return false, fmt.Errorf("read database header: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("open database header: %w", err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal", PreMigrateSuffix} {
		if _, err := os.Lstat(path + suffix); err == nil {
			return false, fmt.Errorf("database file is not a database: %s is missing or empty and recovery files exist", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return true, nil
}
