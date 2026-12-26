package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Filling a large derived table once, in its final order.
//
// A table clustered in an order unrelated to the order its rows are computed
// in is expensive to fill in chunks: each chunk's rows land all over the
// table, and a page is written again for every chunk that touches it. The
// search postings of 540,000 titles took 35.7 GB of log to store 2.9 GB.
//
// SQLiteSideFile computes and sorts the rows in a scratch database beside the
// live one instead, where nobody waits: it reads the live database through a
// read-only attachment and holds no writer. The sorted rows are then appended
// to a new table in short writer turns, each writing its pages once.
//
// The file holds nothing of its own. Its name is in the live database
// (sideFilesTable) before the file exists and until it is deleted, and a later
// run deletes only the files named there: another file in the directory is
// somebody else's, whatever it is called.

// sideFilesTable names the side files of a database, relative to its own
// directory: a database copied elsewhere must not name the original's. It
// exists only while there are any.
const sideFilesTable = "store_side_files"

func init() { RegisterLocalTable(sideFilesTable) }

// activeSideFiles are the side files this process uses now.
var activeSideFiles sync.Map // path -> struct{}

// ForgetActiveSideFiles makes this process treat its side files as another's,
// as the next process does after a crash. Only tests call it.
func ForgetActiveSideFiles() { activeSideFiles.Clear() }

// Abandon closes s as the end of the process does: the file and its name stay.
// Only tests call it.
func (s *SQLiteSideFile) Abandon() {
	s.Detach()
	_ = s.conn.Close()
	_ = s.db.Close()
}

// SQLiteSideFile is a scratch database beside a live one.
type SQLiteSideFile struct {
	live *sql.DB
	path string
	db   *sql.DB
	conn *sql.Conn
	// writer is the connection of the live database the file is attached to.
	writer *sql.Conn
}

// ErrNoSideFile says a database has no file to put one beside.
var ErrNoSideFile = errors.New("store: an in-memory database has no side file")

// OpenSQLiteSideFile creates a side file of db. Statements run by Exec find the
// live database's tables under their own names.
func OpenSQLiteSideFile(ctx context.Context, db *sql.DB) (_ *SQLiteSideFile, err error) {
	var live string
	if err := db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&live); err != nil {
		return nil, err
	}
	if live == "" {
		return nil, ErrNoSideFile
	}
	if err := removeSideFiles(ctx, db, live); err != nil {
		return nil, err
	}
	name := filepath.Base(live) + sideFileMark + rand.Text()
	s := &SQLiteSideFile{live: db, path: filepath.Join(filepath.Dir(live), name)}
	if err := RunBackgroundTx(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+sideFilesTable+`(name TEXT PRIMARY KEY)`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO `+sideFilesTable+`(name) VALUES(?)`, name)
		return err
	}); err != nil {
		return nil, err
	}
	activeSideFiles.Store(s.path, struct{}{})
	defer func() {
		if err != nil {
			err = errors.Join(err, s.Close())
		}
	}()
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		// The file is somebody else's, or there is none: forget the name
		// and leave the file alone.
		activeSideFiles.Delete(s.path)
		s.path = ""
		return nil, errors.Join(err, forgetSideFileName(ctx, db, name))
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	if s.db, err = sql.Open("sqlite", sqliteFileURI(s.path)+"?_pragma=journal_mode(OFF)&_pragma=synchronous(OFF)&_pragma=cache_size(-65536)&_pragma=threads(2)"); err != nil {
		return nil, err
	}
	s.db.SetMaxOpenConns(1)
	if s.conn, err = s.db.Conn(ctx); err != nil {
		return nil, err
	}
	return s, s.Exec(ctx, `ATTACH `+quoteText(sqliteFileURI(live)+"?mode=ro")+` AS live`)
}

// sideFileMark is between the database's name and 26 random letters and digits.
const sideFileMark = ".side-"

var sideFileRandom = regexp.MustCompile(`^[A-Z2-7]{26}$`)

// removeSideFiles deletes the side files an earlier run of this or another
// process left: exactly those named in the database at live. A name that is
// not made from this database's own is only forgotten: the database is a copy
// and the file, if there is one, is the original's or nobody's.
func removeSideFiles(ctx context.Context, db *sql.DB, live string) error {
	if exists, err := sqliteTableExists(ctx, db, sideFilesTable); err != nil || !exists {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM `+sideFilesTable)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		names = append(names, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range names {
		if random, own := strings.CutPrefix(name, filepath.Base(live)+sideFileMark); !own || !sideFileRandom.MatchString(random) {
			if err := forgetSideFileName(ctx, db, name); err != nil {
				return err
			}
			continue
		}
		path := filepath.Join(filepath.Dir(live), name)
		if _, active := activeSideFiles.Load(path); active {
			continue
		}
		if err := forgetSideFile(ctx, db, path); err != nil {
			return err
		}
	}
	return nil
}

// forgetSideFile deletes the file and then its name. A file that cannot be
// deleted, because on Windows a virus scanner or a backup has it open, keeps its
// name, and the next start tries again. It fails nothing: it is only space.
func forgetSideFile(ctx context.Context, db *sql.DB, path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		storeLog().Warn("store: could not delete a scratch file of the upgrade; the next start tries again", "path", path, "err", err)
		return nil
	}
	return forgetSideFileName(ctx, db, filepath.Base(path))
}

func forgetSideFileName(ctx context.Context, db *sql.DB, name string) error {
	return RunBackgroundTx(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+sideFilesTable+` WHERE name=?`, name); err != nil {
			return err
		}
		var left bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+sideFilesTable+`)`).Scan(&left); err != nil || left {
			return err
		}
		_, err := tx.ExecContext(ctx, `DROP TABLE `+sideFilesTable)
		return err
	})
}

// Close deletes the side file.
func (s *SQLiteSideFile) Close() error {
	var errs []error
	s.Detach()
	if s.conn != nil {
		errs = append(errs, s.conn.Close())
	}
	if s.db != nil {
		errs = append(errs, s.db.Close())
	}
	if s.path != "" {
		// A server that stops closes the file too, after its context ended.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.readEnded()
		errs = append(errs, forgetSideFile(ctx, s.live, s.path))
		activeSideFiles.Delete(s.path)
	}
	return errors.Join(errs...)
}

func quoteText(text string) string { return `'` + strings.ReplaceAll(text, `'`, `''`) + `'` }

// Exec runs one statement in the side file. Each read of the live database
// ends with its statement, so a long computation is split into several.
func (s *SQLiteSideFile) Exec(ctx context.Context, query string, args ...any) error {
	defer s.readEnded()
	if _, err := s.conn.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("side file: %.60s: %w", query, err)
	}
	return nil
}

// readEnded tells the live database's reclaimer that the side file's reads are
// over. No connection goes back to a pool of the store with them, so nobody
// else does, and a WAL they held may be truncated now (wal_hold.go).
func (s *SQLiteSideFile) readEnded() {
	gateOfDB(context.Background(), s.live).kickReclaim()
}

// QueryRow reads one row in the side file. The read ends with the row's Scan,
// which the next Turn reports.
func (s *SQLiteSideFile) QueryRow(ctx context.Context, query string, args ...any) *sql.Row {
	return s.conn.QueryRowContext(ctx, query, args...)
}

// Turn runs step in a background writer turn of the live database, a chunk
// (RunChunkTx), with the side file attached to it read-only as "side".
func (s *SQLiteSideFile) Turn(ctx context.Context, step OnlineStep) (done bool, err error) {
	if s.writer == nil {
		conn, err := s.live.Conn(ctx)
		if err != nil {
			return false, err
		}
		s.writer = conn
		if _, err := conn.ExecContext(ctx, `ATTACH `+quoteText(sqliteFileURI(s.path)+"?mode=ro")+` AS side`); err != nil {
			s.Detach()
			return false, err
		}
	}
	// The turn may have to wait for the WAL, and a read through the attachment
	// or by the new writer connection may be what kept it from being truncated.
	s.readEnded()
	err = runChunkTxOn(ctx, s.live, s.writer, func(tx *sql.Tx) error {
		done, err = step(ctx, tx)
		return err
	})
	return done && err == nil, err
}

// Detach gives the writer connection up; the next turn takes another. The pool
// does not get it back: a turn may have replaced a table that its session's
// TEMP triggers are on, and those follow the old one.
func (s *SQLiteSideFile) Detach() {
	if s.writer != nil {
		_ = s.writer.Raw(func(any) error { return driver.ErrBadConn })
		_ = s.writer.Close()
		s.writer = nil
	}
}

// SQLiteTurnPace paces the turns of one stage of a fill: Step's ChunkRows says
// how many rows each may take.
type SQLiteTurnPace struct{ pace chunkPace }

func (p *SQLiteTurnPace) Step(step OnlineStep) OnlineStep {
	return func(ctx context.Context, tx *sql.Tx) (bool, error) {
		began := time.Now()
		done, err := step(withChunkPace(ctx, &p.pace), tx)
		p.pace.observe(time.Since(began))
		return done, err
	}
}

// SQLiteIndexAsTable is index as a table of its own, for a fill to append to in
// short turns. SQLite builds an index in one statement that holds the writer
// until it is done, 47 seconds for 41 million rows, and nothing can split it.
//
// An index of a WITHOUT ROWID table and a WITHOUT ROWID table with the same
// columns in the same order are the same b-tree of the same records: the
// indexed columns, then what is left of the table's primary key. columns
// declares them all, and key names the indexed ones. The table must be created
// after the one the index is for: SQLite reads its schema in that order.
func SQLiteIndexAsTable(name, columns, key string) string {
	return "CREATE TABLE " + name + "(" + columns + ", PRIMARY KEY(" + key + ")) WITHOUT ROWID;"
}

// AdoptSQLiteIndex makes the table that SQLiteIndexAsTable declared the index
// it was filled to be. Only its entry in the schema changes, as when a table
// swap renames an index (tableSwap.renameIndexes). The caller has filled both
// tables from the same rows.
func AdoptSQLiteIndex(ctx context.Context, tx *sql.Tx, table string, index SQLiteIndex) (err error) {
	on, _, err := indexBuildTarget(index.DDL)
	if err != nil {
		return err
	}
	var version int64
	if err := tx.QueryRowContext(ctx, `PRAGMA main.schema_version`).Scan(&version); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA writable_schema=ON`); err != nil {
		return err
	}
	defer func() {
		if _, rerr := tx.ExecContext(context.WithoutCancel(ctx), `PRAGMA writable_schema=RESET`); err == nil {
			err = rerr
		}
	}()
	res, err := tx.ExecContext(ctx, `UPDATE main.sqlite_schema SET type='index',name=?,tbl_name=?,sql=? WHERE type='table' AND name=?`,
		index.Name, on, index.DDL, table)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, fmt.Errorf("store: table %s is not in the schema", table))
	}
	// Every other connection reads the schema again.
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA main.schema_version=%d`, version+1))
	return err
}
