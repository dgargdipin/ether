package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/livestat"
)

// Where the WAL is, and how big it is.
//
// SQLite names the WAL after the file it opened: sqlite3_db_filename, which
// PRAGMA database_list reports for main, plus "-wal". That name is the only
// one this package measures. A name rebuilt from the DSN differs from it
// wherever SQLite's reading of the DSN and ours differ (a file: URI with an
// empty authority on Windows, a symbolic link, a relative directory), and a
// measure of a file that is not there read as an empty WAL: the budget of
// chunk writers was never enforced on Windows.

// sqliteMainFile is the file SQLite opened as main on q, "" for an
// in-memory or temporary database.
func sqliteMainFile(ctx context.Context, q driver.QueryerContext) (string, error) {
	rows, err := q.QueryContext(ctx, `PRAGMA database_list`, nil)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	values := make([]driver.Value, len(rows.Columns()))
	for {
		if err := rows.Next(values); err != nil {
			if errors.Is(err, io.EOF) {
				return "", errors.New("store: PRAGMA database_list has no main database")
			}
			return "", err
		}
		if len(values) < 3 {
			return "", errors.New("store: PRAGMA database_list has no file column")
		}
		if name, _ := values[1].(string); name != "main" {
			continue
		}
		switch file := values[2].(type) {
		case string:
			return file, nil
		case []byte:
			return string(file), nil
		case nil:
			return "", nil
		default:
			return "", fmt.Errorf("store: PRAGMA database_list file is %T", file)
		}
	}
}

// walFileOf is the WAL that SQLite keeps beside dbFile, the name it opened.
func walFileOf(dbFile string) string { return dbFile + "-wal" }

// SQLiteWALFile is the WAL of the database file db has open, "" when db is
// in memory.
func SQLiteWALFile(ctx context.Context, db *sql.DB) (string, error) {
	file, err := sqlitePath(ctx, db)
	if err != nil || file == "" {
		return "", err
	}
	return walFileOf(file), nil
}

// WALSize is the size of db's WAL on disk: 0 when it has none (in memory,
// or nothing written yet). A WAL that is there but cannot be measured is
// an error, never 0.
func WALSize(ctx context.Context, db *sql.DB) (int64, error) {
	wal, err := SQLiteWALFile(ctx, db)
	if err != nil || wal == "" {
		return 0, err
	}
	return measureWAL(wal)
}

// walMeasureLogged holds the WALs whose failed measure has been logged.
var walMeasureLogged sync.Map

// measureWAL is the size of the WAL file at path, read from the file
// itself (livestat): on Windows a stat by path says 0 bytes for as long as
// SQLite holds the WAL open. A WAL that is not there (nothing written yet,
// or removed when the last connection closed) is 0 bytes, and is the only
// failure that is. Any other failure is returned, and logged once per
// path: it says nothing about the size, so its callers count it as over
// their limit.
func measureWAL(path string) (int64, error) {
	size, err := livestat.Size(path)
	switch {
	case err == nil:
		return size, nil
	case errors.Is(err, fs.ErrNotExist):
		return 0, nil
	}
	err = fmt.Errorf("store: measure the write-ahead log: %w", err)
	if _, logged := walMeasureLogged.LoadOrStore(path, struct{}{}); !logged {
		storeLog().Error("store: could not measure the write-ahead log; it counts as over its budget until it is truncated",
			"wal", path, "err", err)
	}
	return 0, err
}

// walLogValue is a WAL measure for a log line.
func walLogValue(size int64, err error) any {
	if err != nil {
		return "unmeasured: " + err.Error()
	}
	return size
}

// sqliteURIPath is the file named by an SQLite file: URI, as SQLite reads
// it (sqlite3ParseUri): an authority, when there is one, is empty or
// localhost, the path is percent-decoded, and on Windows the slash before a
// drive letter is not part of it. ok is false for a DSN that is not a URI.
func sqliteURIPath(dsn string, windows bool) (path string, options url.Values, ok bool) {
	rest, params, _ := strings.Cut(dsn, "?")
	uri, ok := strings.CutPrefix(rest, "file:")
	if !ok {
		return rest, nil, false
	}
	options, _ = url.ParseQuery(params)
	if authority, ok := strings.CutPrefix(uri, "//"); ok {
		host, tail, _ := strings.Cut(authority, "/")
		if host != "" && !strings.EqualFold(host, "localhost") {
			// SQLite refuses this URI; keep it whole so that it names no
			// other file's gate.
			return uri, options, true
		}
		uri = "/" + tail
	}
	if decoded, err := url.PathUnescape(uri); err == nil {
		uri = decoded
	}
	if windows && len(uri) >= 3 && uri[0] == '/' && uri[2] == ':' && 'a' <= uri[1]|0x20 && uri[1]|0x20 <= 'z' {
		uri = uri[1:]
	}
	return uri, options, true
}

// sqliteDSNFile is the absolute name of the file a DSN opens, "" for an
// in-memory database. It names the file's write gate. It is not the name
// SQLite opened, which only the connection knows (sqliteMainFile).
func sqliteDSNFile(dsn string) string {
	path, options, uri := sqliteURIPath(dsn, runtime.GOOS == "windows")
	if uri && options.Get("mode") == "memory" {
		return ""
	}
	if path == "" || path == ":memory:" {
		return ""
	}
	if abs, err := filepath.Abs(filepath.FromSlash(path)); err == nil {
		path = abs
	}
	return path
}
