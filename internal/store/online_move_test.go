package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// MoveTestTarget creates an empty schema on the server named by
// TestPostgresEnv and returns a URL that uses it; the schema is dropped
// when the test ends. The test is skipped without a server.
func moveTestTarget(t *testing.T) string {
	t.Helper()
	target, ok := NewTestPostgresTarget(t)
	if !ok {
		t.Skip(TestPostgresEnv + " is not set")
	}
	return target
}

const moveTestSchema = `
CREATE TABLE move_parent(id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, v REAL, b BLOB);
CREATE TABLE move_child(pid INTEGER NOT NULL REFERENCES move_parent(id) ON DELETE CASCADE, k TEXT NOT NULL, val TEXT, PRIMARY KEY(pid, k));
CREATE TABLE move_text(k TEXT PRIMARY KEY, n INTEGER NOT NULL DEFAULT 0);`

const moveTestSchemaPG = `
CREATE TABLE move_parent(id BIGINT PRIMARY KEY, name TEXT NOT NULL UNIQUE, v DOUBLE PRECISION, b BYTEA);
CREATE TABLE move_child(pid BIGINT NOT NULL REFERENCES move_parent(id) ON DELETE CASCADE, k TEXT NOT NULL, val TEXT, PRIMARY KEY(pid, k));
CREATE TABLE move_text(k TEXT PRIMARY KEY, n BIGINT NOT NULL DEFAULT 0);`

func TestPostgresMoveRowFallbackReleasesEachSavepoint(t *testing.T) {
	pgURL(t)
	db := OpenTest(t)
	ctx, stats := WithQueryStats(t.Context())
	stats.TrackAllStatements()
	if _, err := db.ExecContext(ctx, `CREATE TABLE move_retry(id BIGINT PRIMARY KEY, name TEXT NOT NULL UNIQUE);
		INSERT INTO move_retry VALUES(1,'taken');`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	table := &moveTable{name: "move_retry", dstCols: []string{"id", "name"}, pk: []int{0}}
	move := &OnlineMove{}
	rows := []moveRow{
		{key: "2", vals: []any{int64(2), "taken"}},
		{key: "3", vals: []any{int64(3), "taken"}},
		{key: "4", vals: []any{int64(4), "new"}},
	}
	refused, err := move.writeRows(ctx, tx, table, rows)
	if err != nil || !slices.Equal(refused, []string{"2", "3"}) {
		t.Fatalf("refused rows = %v, err=%v", refused, err)
	}
	var released int64
	for _, statement := range stats.Statements() {
		if statement.SQL == "RELEASE SAVEPOINT ether_move_row" {
			released += statement.Count
		}
	}
	if released != int64(len(rows)) {
		t.Errorf("row savepoints released = %d, want %d", released, len(rows))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM move_retry WHERE id IN (1,4)`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("original and accepted rows = %d, err=%v", count, err)
	}
}

type moveFixture struct {
	ctx    context.Context
	fail   context.CancelCauseFunc
	src    *sql.DB
	target string
	pg     *sql.DB
	dir    string
}

func newMoveFixture(t *testing.T, rows int) *moveFixture {
	t.Helper()
	ctx, fail := fixtureWriterContext(t)
	target := moveTestTarget(t)
	dir := t.TempDir()
	src, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Close() })
	if _, err := src.ExecContext(ctx, moveTestSchema); err != nil {
		t.Fatal(err)
	}
	pg, _, err := OpenWith(ctx, Options{Driver: "postgres", URL: target})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	if _, err := pg.ExecContext(ctx, moveTestSchemaPG); err != nil {
		t.Fatal(err)
	}
	tx, err := src.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= rows; i++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO move_parent(id,name,v,b) VALUES(?,?,?,?)`, i, fmt.Sprintf("p%06d", i), float64(i)/3, []byte{byte(i), 0, byte(i >> 8)}); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"a", "b'q", "ç"} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO move_child(pid,k,val) VALUES(?,?,?)`, i, k, strings.Repeat("x", i%7)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO move_text(k,n) VALUES(?,?)`, fmt.Sprintf("key-%d", i), i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return &moveFixture{ctx: ctx, fail: fail, src: src, target: target, pg: pg, dir: dir}
}

// moveWriter changes every table while a move runs: inserts, updates,
// deletes, a primary key change and INSERT OR REPLACE over a unique name.
type moveWriter struct {
	db     *sql.DB
	next   atomic.Int64
	writes atomic.Int64
	// pause, held, stops the writer between two writes.
	pause sync.Mutex
	stop  context.CancelFunc
	done  chan error
	join  sync.Once
	err   error
}

func startMoveWriter(t *testing.T, f *moveFixture, db *sql.DB, first int64) *moveWriter {
	t.Helper()
	runFixtureCheckpointer(t, f.src)
	ctx, stop := context.WithCancel(WithSQLiteBackgroundWriter(f.ctx))
	w := &moveWriter{db: db, stop: stop, done: make(chan error, 1)}
	t.Cleanup(func() { w.halt(t) })
	w.next.Store(first)
	wal := filepath.Join(f.dir, "ether.db-wal")
	go func() {
		// Background work at full speed, like a catalogue import: it can
		// outpace the replay, and the move holds it for its final
		// convergence.
		// halt cancels a write the move holds.
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
				w.done <- nil
				return
			default:
			}
			// Keep the 128 MiB fixture guard as a failure check. Pace the
			// producer at the normal WAL budget, before it takes admission
			// or the pause mutex the copy uses to check its checkpoints.
			err := WaitWALBudget(ctx, db)
			// The checkpoint callback needs pause even when the move has
			// held background work. Wait for admission before locking it.
			var section context.Context
			if err == nil {
				section, err = BackgroundSection(ctx, db)
			}
			if err == nil {
				w.pause.Lock()
				err = w.step(section, i)
				w.pause.Unlock()
			}
			if err != nil && ctx.Err() != nil {
				w.done <- nil
				return
			}
			if err == nil {
				err = checkFixtureWAL(wal)
			}
			if err != nil {
				f.fail(err)
				w.done <- err
				return
			}
			w.writes.Add(1)
		}
	}()
	return w
}

func (w *moveWriter) step(ctx context.Context, i int) error {
	id := w.next.Add(1)
	n, _ := rand.Int(rand.Reader, big.NewInt(id))
	other := n.Int64() + 1
	var err error
	switch i % 8 {
	case 0:
		_, err = w.db.ExecContext(ctx, `INSERT INTO move_parent(id,name,v) VALUES(?,?,?)`, id, fmt.Sprintf("p%06d", id), 1.5)
		if err == nil {
			_, err = w.db.ExecContext(ctx, `INSERT INTO move_child(pid,k,val) VALUES(?,?,?)`, id, "new", "fresh")
		}
	case 1:
		_, err = w.db.ExecContext(ctx, `UPDATE move_parent SET v=v+1, b=? WHERE id=?`, []byte("changed"), other)
	case 2:
		_, err = w.db.ExecContext(ctx, `DELETE FROM move_parent WHERE id=?`, other)
	case 3:
		_, err = w.db.ExecContext(ctx, `UPDATE move_child SET val=val||'!' WHERE pid=?`, other)
	case 4:
		_, err = w.db.ExecContext(ctx, `INSERT INTO move_text(k,n) VALUES(?,1) ON CONFLICT(k) DO UPDATE SET n=n+1`, fmt.Sprintf("key-%d", other))
	case 5:
		_, err = w.db.ExecContext(ctx, `UPDATE move_text SET k=k||'-moved' WHERE k=?`, fmt.Sprintf("key-%d", other))
	case 6:
		// Replaces whatever row holds this name: a delete no DELETE trigger sees.
		_, err = w.db.ExecContext(ctx, `INSERT OR REPLACE INTO move_parent(id,name,v) VALUES(?,?,?)`, id, fmt.Sprintf("p%06d", other), 9.0)
	case 7:
		_, err = w.db.ExecContext(ctx, `DELETE FROM move_text WHERE k=?`, fmt.Sprintf("key-%d", other))
	}
	if err != nil && !IsWriteContention(err) && !strings.Contains(err.Error(), "constraint failed") {
		return err
	}
	return nil
}

func (w *moveWriter) halt(t *testing.T) {
	t.Helper()
	w.join.Do(func() {
		w.stop()
		w.err = <-w.done
	})
	if w.err != nil {
		t.Fatal(w.err)
	}
}

// moveContents is every row of the test tables, as text, sorted.
func moveContents(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, q := range []struct{ table, sql string }{
		{"move_parent", `SELECT id, name, v, b FROM move_parent`},
		{"move_child", `SELECT pid, k, val FROM move_child`},
		{"move_text", `SELECT k, n FROM move_text`},
	} {
		rows, err := db.Query(q.sql)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			parts := make([]string, len(vals))
			for i, v := range vals {
				switch x := v.(type) {
				case []byte:
					parts[i] = hex.EncodeToString(x)
				case nil:
					parts[i] = "NULL"
				default:
					parts[i] = fmt.Sprint(x)
				}
			}
			out[q.table] = append(out[q.table], strings.Join(parts, "|"))
		}
		rows.Close()
		sort.Strings(out[q.table])
	}
	return out
}

func compareMoveContents(t *testing.T, src, dst *sql.DB) {
	t.Helper()
	a, b := moveContents(t, src), moveContents(t, dst)
	for table, rows := range a {
		if len(rows) != len(b[table]) {
			t.Fatalf("%s: SQLite has %d rows, PostgreSQL %d", table, len(rows), len(b[table]))
		}
		for i := range rows {
			if rows[i] != b[table][i] {
				t.Fatalf("%s: row %d differs:\n SQLite     %s\n PostgreSQL %s", table, i, rows[i], b[table][i])
			}
		}
	}
}

func runMove(t *testing.T, f *moveFixture, o OnlineMoveOptions) (*OnlineMove, *OnlineMoveReport) {
	t.Helper()
	ctx := f.ctx
	o.Source, o.TargetURL = f.src, f.target
	m, err := OpenOnlineMove(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if err := m.Run(ctx); err != nil {
		t.Fatal(errors.Join(err, context.Cause(ctx)))
	}
	return m, nil
}

func cutover(t *testing.T, f *moveFixture, m *OnlineMove) *OnlineMoveReport {
	t.Helper()
	ctx := f.ctx
	report, err := m.Cutover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveSourceCapture(ctx); err != nil {
		t.Fatal(err)
	}
	m.Close()
	return report
}

func TestOnlineMoveConvergesUnderWrites(t *testing.T) {
	f := newMoveFixture(t, 3000)
	w := startMoveWriter(t, f, f.src, 3000)
	var walResets atomic.Int64
	walPath := filepath.Join(f.dir, "ether.db-wal")
	m, _ := runMove(t, f, OnlineMoveOptions{ChunkRows: 200, ReplayRows: 300, AfterChunk: func(string, int64) error {
		// The WAL stays bounded: between two chunks nothing of the copy
		// holds a read snapshot, so with the writer paused a TRUNCATE
		// checkpoint copies every frame back and empties the WAL. A reader
		// on an old snapshot would make it report busy.
		w.pause.Lock()
		defer w.pause.Unlock()
		var busy, logged, done int
		if err := f.src.QueryRowContext(f.ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logged, &done); err != nil {
			return err
		}
		if busy != 0 && logged == -1 {
			// The store's own WAL-budget checkpoint holds the checkpoint
			// lock; a reader pinning a snapshot reports logged >= 0.
			return nil
		}
		if busy != 0 || logged != done {
			return fmt.Errorf("WAL pinned between chunks: busy=%d logged=%d checkpointed=%d", busy, logged, done)
		}
		if st, err := os.Stat(walPath); err == nil && st.Size() != 0 {
			return fmt.Errorf("WAL still holds %d bytes after a full checkpoint", st.Size())
		}
		walResets.Add(1)
		return nil
	}})
	// Writes continue during the verification and the catch-up too.
	if err := m.Run(f.ctx); err != nil {
		t.Fatal(errors.Join(err, context.Cause(f.ctx)))
	}
	w.halt(t)
	if walResets.Load() == 0 {
		t.Fatal("the WAL was never checked between chunks")
	}
	if w.writes.Load() < 50 {
		t.Fatalf("only %d writes ran during the move", w.writes.Load())
	}
	report := cutover(t, f, m)
	compareMoveContents(t, f.src, f.pg)
	byTable := map[string]OnlineMoveTableReport{}
	for _, r := range report.Tables {
		byTable[r.Table] = r
	}
	for _, table := range []string{"move_parent", "move_child", "move_text"} {
		var n int64
		if err := f.src.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if byTable[table].Rows != n {
			t.Fatalf("%s: report says %d rows, SQLite has %d", table, byTable[table].Rows, n)
		}
	}
	if installed, err := MoveCaptureInstalled(context.Background(), f.src); err != nil || installed {
		t.Fatalf("change capture left on SQLite: %v %v", installed, err)
	}
	if err := CheckRestoreFinished(context.Background(), f.pg); err != nil {
		t.Fatal(err)
	}
	t.Logf("writes during the move: %d (held %d times); cutover replayed %d, rechecked %d, %d statements", w.writes.Load(), BackgroundHoldWaits(context.Background(), f.src), report.Replayed, report.Rechecked, report.Statements)
}

var errCrash = errors.New("simulated crash")

func expectMoveTableReport(t *testing.T, report *OnlineMoveReport, table string, rows int64, sum uint64, owned bool) {
	t.Helper()
	want := OnlineMoveTableReport{Table: table, Rows: rows, Checksum: sum, Owned: owned}
	for _, got := range report.Tables {
		if got.Table == table {
			if got != want {
				t.Fatalf("%s report = %+v, want %+v", table, got, want)
			}
			return
		}
	}
	t.Fatalf("report is missing %s", table)
}

func TestOnlineMoveReportsCascadeAcrossReplayAndResume(t *testing.T) {
	f := newMoveFixture(t, 3)
	ctx := context.Background()
	o := OnlineMoveOptions{Source: f.src, TargetURL: f.target, ReplayRows: 1}
	m, _ := runMove(t, f, o)
	deleteAfterUpdate := func(id int64) {
		t.Helper()
		if _, err := f.src.Exec(`UPDATE move_parent SET v=v+1 WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := f.src.Exec(`DELETE FROM move_parent WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
	}

	// The first batch contains only the earlier parent update. Its source
	// lookup sees the later delete, while the child's journal keys still wait.
	deleteAfterUpdate(1)
	entries, err := m.readJournal(ctx, f.src, m.applied, 0)
	if err != nil || len(entries) == 0 || entries[0].table != "move_parent" || entries[0].key != "1" {
		t.Fatalf("journal after update and cascade = %+v, err = %v", entries, err)
	}
	childEntries := 0
	for _, e := range entries[1:] {
		if e.table == "move_child" {
			childEntries++
		}
	}
	if childEntries != 3 {
		t.Fatalf("journal has %d child entries after the first parent entry, want 3", childEntries)
	}
	if n, err := m.replayRound(ctx, 1); err != nil || n != 1 || m.applied != entries[0].seq {
		t.Fatalf("first replay = %d, applied = %d, err = %v", n, m.applied, err)
	}
	var children int
	if err := f.pg.QueryRow(`SELECT COUNT(*) FROM move_child WHERE pid=1`).Scan(&children); err != nil || children != 0 {
		t.Fatalf("child rows after the parent-only batch = %d, err = %v", children, err)
	}
	m.Close()
	m, err = OpenOnlineMove(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if !m.Ready() || m.applied != entries[0].seq {
		t.Fatalf("resumed move ready = %v, applied = %d", m.Ready(), m.applied)
	}
	deleteAfterUpdate(2)
	if _, err := f.src.Exec(`UPDATE move_parent SET v=12.5, b=? WHERE id=3`, []byte{0, 239}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.src.Exec(`UPDATE move_child SET val='retained' WHERE pid=3 AND k=?`, "b'q"); err != nil {
		t.Fatal(err)
	}
	report := cutover(t, f, m)
	compareMoveContents(t, f.src, f.pg)
	contents := moveContents(t, f.pg)
	if want := []string{"3|p000003|12.5|00ef"}; !slices.Equal(contents["move_parent"], want) {
		t.Fatalf("move_parent rows = %v, want %v", contents["move_parent"], want)
	}
	if want := []string{"3|a|xxx", "3|b'q|retained", "3|ç|xxx"}; !slices.Equal(contents["move_child"], want) {
		t.Fatalf("move_child rows = %v, want %v", contents["move_child"], want)
	}
	parentSum := rowHash([]any{int64(3), "p000003", 12.5, []byte{0, 239}}, []string{kindInteger, kindText, kindReal, kindBlob})
	childKinds := []string{kindInteger, kindText, kindText}
	childSum := rowHash([]any{int64(3), "a", "xxx"}, childKinds) +
		rowHash([]any{int64(3), "b'q", "retained"}, childKinds) +
		rowHash([]any{int64(3), "ç", "xxx"}, childKinds)
	expectMoveTableReport(t, report, "move_parent", 1, parentSum, false)
	expectMoveTableReport(t, report, "move_child", 3, childSum, false)
}

func TestOnlineMoveReportsTriggerWrittenRows(t *testing.T) {
	f := newMoveFixture(t, 2)
	RegisterLocalTable("move_trigger_audit")
	if _, err := f.pg.Exec(`
CREATE TABLE move_trigger_audit(id BIGINT PRIMARY KEY);
CREATE FUNCTION move_maintain_text() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	IF TG_OP = 'INSERT' THEN
		INSERT INTO move_trigger_audit VALUES (NEW.id);
		UPDATE move_text SET n=n+10 WHERE k='key-'||NEW.id;
	ELSE
		DELETE FROM move_text WHERE k='key-'||OLD.id;
	END IF;
	RETURN NULL;
END $$;
CREATE TRIGGER move_maintain_text_insert AFTER INSERT ON move_parent
	FOR EACH ROW EXECUTE FUNCTION move_maintain_text();
CREATE CONSTRAINT TRIGGER move_maintain_text_delete AFTER DELETE ON move_parent
	DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION move_maintain_text();`); err != nil {
		t.Fatal(err)
	}
	m, _ := runMove(t, f, OnlineMoveOptions{ReplayRows: 1})
	// The ending fired the insert trigger. The live delete trigger then
	// removes an owned row whose key SQLite never journals.
	if _, err := f.src.Exec(`DELETE FROM move_parent WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	report := cutover(t, f, m)
	contents := moveContents(t, f.pg)
	if want := []string{"key-2|12"}; !slices.Equal(contents["move_text"], want) {
		t.Fatalf("move_text rows = %v, want %v", contents["move_text"], want)
	}
	sum := rowHash([]any{"key-2", int64(12)}, []string{kindText, kindInteger})
	expectMoveTableReport(t, report, "move_text", 1, sum, true)
}

// A second handle to the SQLite file, opened before the capture goes on
// (another *sql.DB of this process, as the switch's own handle is), writes
// through the copy on connections it opened before then. The write gate it
// shares with the source carries the capture: every row it writes reaches
// PostgreSQL, and the move's check and the contents match.
func TestOnlineMoveRecordsASecondHandlesWrites(t *testing.T) {
	f := newMoveFixture(t, 2000)
	ctx := context.Background()
	other, err := Open(ctx, f.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	// Open several of its connections now, before the capture.
	var conns []*sql.Conn
	for range 4 {
		c, err := other.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := c.QueryRowContext(ctx, `SELECT COUNT(*) FROM move_parent`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		c.Close()
	}
	w := startMoveWriter(t, f, other, 2000)
	m, _ := runMove(t, f, OnlineMoveOptions{ChunkRows: 150})
	w.halt(t)
	if w.writes.Load() < 50 {
		t.Fatalf("only %d writes ran during the move", w.writes.Load())
	}
	cutover(t, f, m)
	compareMoveContents(t, f.src, f.pg)
}

func TestOnlineMoveTrimReclaimsWALWithASecondHandle(t *testing.T) {
	src, gate, path := openHoldDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	other, err := Open(ctx, filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	if gateOfDB(ctx, other) != gate {
		t.Fatal("the two handles do not share a writer gate")
	}
	insert := `INSERT INTO ` + moveJournal + `(tbl,k) VALUES('hold_rows',?)`
	res, err := src.ExecContext(ctx, insert, "applied")
	if err != nil {
		t.Fatal(err)
	}
	applied, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}

	// Keep the WAL hold active until both the trim and the other handle's
	// next background section have reached their respective waits.
	endRead := sync.OnceFunc(pinSnapshot(t, src))
	defer endRead()
	holdBehind(t, src, gate)
	m := &OnlineMove{src: src, applied: applied}
	trimmed := make(chan error, 1)
	go func() { trimmed <- m.trim(ctx) }()
	awaitHold(t, gate, 1)
	gate.mu.Lock()
	backgroundHeld := gate.bgHeld != nil
	gate.mu.Unlock()
	if !backgroundHeld {
		t.Fatal("trim is waiting on the WAL while background writers can still append to it")
	}

	before := BackgroundHoldWaits(ctx, other)
	written := make(chan error, 1)
	go func() {
		section, err := BackgroundSection(WithSQLiteBackgroundWriter(ctx), other)
		if err == nil {
			_, err = other.ExecContext(section, insert, "background")
		}
		written <- err
	}()
	for BackgroundHoldWaits(ctx, other) == before {
		select {
		case err := <-written:
			t.Fatalf("second handle's background write finished during the hold: %v", err)
		default:
			runtime.Gosched()
		}
	}
	if _, err := other.ExecContext(ctx, insert, "foreground"); err != nil {
		t.Fatalf("foreground write during the hold: %v", err)
	}
	endRead()
	if err := <-trimmed; err != nil {
		t.Fatal(err)
	}
	gate.mu.Lock()
	backgroundHeld = gate.bgHeld != nil
	gate.mu.Unlock()
	if backgroundHeld {
		t.Fatal("trim left background writers held after reclaiming the WAL")
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	var remaining, alreadyApplied int
	if err := src.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(seq <= ?), 0) FROM `+moveJournal, applied).Scan(&remaining, &alreadyApplied); err != nil {
		t.Fatal(err)
	}
	if remaining != 2 || alreadyApplied != 0 {
		t.Fatalf("journal keeps %d entries, %d already applied, want 2 new entries", remaining, alreadyApplied)
	}
}

func TestOnlineMoveResumesAfterCrash(t *testing.T) {
	f := newMoveFixture(t, 2000)
	ctx := f.ctx
	w := startMoveWriter(t, f, f.src, 2000)
	chunks := 0
	m, err := OpenOnlineMove(ctx, OnlineMoveOptions{Source: f.src, TargetURL: f.target, ChunkRows: 150, AfterChunk: func(table string, rows int64) error {
		chunks++
		if table == "move_child" && rows >= 1500 {
			return errCrash
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Run(ctx); !errors.Is(err, errCrash) {
		t.Fatalf("Run = %v", err)
	}
	m.Close() // the process stops: the target and the journal keep the move
	var cursor sql.NullString
	if err := f.pg.QueryRow(`SELECT cursor FROM ether_online_move_tables WHERE name='move_child'`).Scan(&cursor); err != nil || !cursor.Valid {
		t.Fatalf("no saved cursor: %v %v", cursor, err)
	}
	resumedChunks := 0
	m, err = OpenOnlineMove(ctx, OnlineMoveOptions{Source: f.src, TargetURL: f.target, ChunkRows: 150, AfterChunk: func(table string, rows int64) error {
		resumedChunks++
		if table == "move_parent" {
			return fmt.Errorf("the resumed move copied move_parent again")
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	w.halt(t)
	cutover(t, f, m)
	compareMoveContents(t, f.src, f.pg)
	t.Logf("chunks before the crash %d, after %d", chunks, resumedChunks)
}

// moveEndingProbe, when set, runs as the after half of two restore hooks
// registered only in this package's tests.
var moveEndingProbe func(name string) error

func init() {
	for _, name := range []string{"zz_move_probe_a", "zz_move_probe_b"} {
		RegisterRestore(name, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
			return func(context.Context, *sql.Tx) error {
				if moveEndingProbe != nil {
					return moveEndingProbe(name)
				}
				return nil
			}, nil
		})
	}
}

// A stop in the copy's ending (the restore hooks) resumes after the last
// finished hook: neither the copy nor a finished hook runs again, and the
// journal carries the writes made meanwhile.
func TestOnlineMoveResumesInsideItsEnding(t *testing.T) {
	f := newMoveFixture(t, 800)
	ctx := f.ctx
	// A receipt of a component this build no longer registers (the app's
	// retired title_match) stays behind on SQLite: the target keeps its own
	// receipts, so startup on PostgreSQL migrates nothing again.
	if _, err := f.src.ExecContext(ctx, `INSERT INTO schema_migrations(component,version) VALUES('title_match',1)`); err != nil {
		t.Fatal(err)
	}
	runs := map[string]int{}
	moveEndingProbe = func(name string) error {
		runs[name]++
		if name == "zz_move_probe_b" && runs[name] == 1 {
			return errCrash
		}
		return nil
	}
	t.Cleanup(func() { moveEndingProbe = nil })
	m, err := OpenOnlineMove(ctx, OnlineMoveOptions{Source: f.src, TargetURL: f.target, ChunkRows: 150})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	w := startMoveWriter(t, f, f.src, 800)
	if err := m.Run(ctx); !errors.Is(err, errCrash) {
		t.Fatalf("Run = %v", err)
	}
	m.Close()
	m, err = OpenOnlineMove(ctx, OnlineMoveOptions{Source: f.src, TargetURL: f.target, ChunkRows: 150, AfterChunk: func(table string, rows int64) error {
		return fmt.Errorf("the resumed move copied %s again", table)
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if runs["zz_move_probe_a"] != 1 || runs["zz_move_probe_b"] != 2 {
		t.Fatalf("hook runs = %v, want the finished hook once and the stopped one again", runs)
	}
	w.halt(t)
	cutover(t, f, m)
	compareMoveContents(t, f.src, f.pg)
	var orphans int
	if err := f.pg.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE component='title_match'`).Scan(&orphans); err != nil || orphans != 0 {
		t.Fatalf("retired receipt on PostgreSQL: %d %v", orphans, err)
	}
	if err := Migrate(ctx, f.pg); err != nil {
		t.Fatalf("startup migrations after the move: %v", err)
	}
}

func TestOnlineMoveVerifiesJournalDeltas(t *testing.T) {
	f := newMoveFixture(t, 90)
	ctx := context.Background()
	m, err := OpenOnlineMove(ctx, OnlineMoveOptions{
		Source: f.src, TargetURL: f.target, ChunkRows: 30, ReplayRows: 8, CutoverRecheck: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	// Commit writes before each successive chunk's snapshot. Updating a
	// row forces a journal lookup and inserting past the original last key
	// proves the scan does not follow the writer's growing key range.
	writes := []int{12, 5, 2}
	chunks := 0
	m.beforeVerifyChunk = func(table string) {
		if table != "move_parent" {
			return
		}
		if chunks >= len(writes) {
			t.Fatal("verification chased rows inserted past the initial last key")
		}
		first := chunks*30 + 1
		if _, err := f.src.Exec(`UPDATE move_parent SET v=v+1 WHERE id>=? AND id<?`, first, first+writes[chunks]-1); err != nil {
			t.Fatal(err)
		}
		if _, err := f.src.Exec(`INSERT INTO move_parent(id,name) VALUES (?,?)`, 100+chunks, fmt.Sprintf("tail%d", chunks)); err != nil {
			t.Fatal(err)
		}
		chunks++
	}
	var reads []int64
	var last int64
	m.verifyJournalRead = func(table string, after, through, entries int64) {
		if table != "move_parent" {
			return
		}
		if len(reads) > 0 && after != last {
			t.Fatalf("journal scan started at %d, want previous end %d", after, last)
		}
		reads, last = append(reads, entries), through
	}
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	// The UNIQUE name trigger records each update's existing key, and
	// the AFTER trigger records the update itself. An insert adds one entry.
	want := []int64{23, 9, 3}
	if !slices.Equal(reads, want) || chunks != len(writes) {
		t.Fatalf("verified %d chunks with journal reads %v, want %v", chunks, reads, want)
	}
	var retained int
	if err := f.src.QueryRow(`SELECT COUNT(*) FROM ` + moveJournal).Scan(&retained); err != nil || retained != 0 {
		t.Fatalf("journal after catch-up retained %d entries: %v", retained, err)
	}
	if n, err := m.recheckSize(ctx); err != nil || n > m.o.CutoverRecheck {
		t.Fatalf("final recheck needs %d keys, want at most %d: %v", n, m.o.CutoverRecheck, err)
	}
	if _, err := f.src.Exec(`UPDATE move_parent SET v=v+1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	report := cutover(t, f, m)
	if report.Replayed != 2 || report.Rechecked != 1 {
		t.Fatalf("cutover replayed %d entries and rechecked %d keys, want two entries for one key", report.Replayed, report.Rechecked)
	}
	t.Logf("journal reads per chunk: %v; journal entries retained: %d; final delta: %d entries, %d key", reads, retained, report.Replayed, report.Rechecked)
	compareMoveContents(t, f.src, f.pg)
}

func TestOnlineMoveStopsCopyWhenSQLiteLosesCapture(t *testing.T) {
	f := newMoveFixture(t, 5)
	chunks := 0
	m, err := OpenOnlineMove(f.ctx, OnlineMoveOptions{
		Source: f.src, TargetURL: f.target, ChunkRows: 1,
		AfterChunk: func(table string, _ int64) error {
			if table != "move_text" {
				return nil
			}
			chunks++
			if chunks > 1 {
				return errors.New("continued copying after capture stopped")
			}
			_, err := f.src.ExecContext(f.ctx, `CREATE TABLE move_text_new AS SELECT * FROM move_text;
				DROP TABLE move_text; ALTER TABLE move_text_new RENAME TO move_text`)
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if err := m.Run(f.ctx); !errors.Is(err, ErrMoveCaptureLost) || !strings.Contains(err.Error(), "changes to move_text are no longer recorded") || chunks != 1 {
		t.Fatalf("copy after capture loss: %d chunks, %v", chunks, err)
	}
}

func TestOnlineMoveVerificationReportsMismatchWithoutRowData(t *testing.T) {
	f := newMoveFixture(t, 0)
	ctx := context.Background()
	const key, value = "private-row-key", 918273645
	if _, err := f.src.ExecContext(ctx, `INSERT INTO move_text(k,n) VALUES(?,?)`, key, value); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	m, err := OpenOnlineMove(ctx, OnlineMoveOptions{
		Source: f.src, TargetURL: f.target, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if err := m.copyAll(ctx); err != nil {
		t.Fatal(err)
	}
	table := m.byName["move_text"]
	for _, tc := range []struct {
		change string
		want   string
	}{
		{`UPDATE move_text SET n=0`, "different_columns=[n]"},
		{`DELETE FROM move_text`, "single_key_rows=0 single_key_matched=false"},
	} {
		logs.Reset()
		res, err := m.tx().ExecContext(ctx, tc.change)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("mutated %d PostgreSQL rows, want 1: %v", n, err)
		}
		err = m.verifyTable(ctx, table)
		if !errors.Is(err, ErrMoveDiverged) || table.verified {
			t.Fatalf("verification must reject the mismatch: %v (verified %v)", err, table.verified)
		}
		report := logs.String()
		for _, field := range []string{"table=move_text", "phase=copy", "copied_rows=1", "applied_seq=0", tc.want} {
			if !strings.Contains(report, field) {
				t.Errorf("verification report is missing %q: %s", field, report)
			}
		}
		for _, private := range []string{key, fmt.Sprint(value)} {
			if strings.Contains(report, private) || strings.Contains(err.Error(), private) {
				t.Error("verification diagnostic contains row data")
			}
		}
	}
}

func TestOnlineMoveAbortLeavesSQLiteAndAnEmptyTarget(t *testing.T) {
	f := newMoveFixture(t, 500)
	ctx := context.Background()
	m, err := OpenOnlineMove(ctx, OnlineMoveOptions{Source: f.src, TargetURL: f.target, ChunkRows: 100, AfterChunk: func(table string, rows int64) error {
		if table == "move_text" {
			return errCrash
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Run(ctx); !errors.Is(err, errCrash) {
		t.Fatalf("Run = %v", err)
	}
	before := moveContents(t, f.src)
	if err := m.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	if installed, err := MoveCaptureInstalled(ctx, f.src); err != nil || installed {
		t.Fatalf("change capture left on SQLite: %v %v", installed, err)
	}
	after := moveContents(t, f.src)
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatal("SQLite changed")
	}
	empty, err := EmptyEtherSchema(ctx, f.pg)
	if err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := f.pg.QueryRow(`SELECT (SELECT COUNT(*) FROM move_parent)+(SELECT COUNT(*) FROM move_child)+(SELECT COUNT(*) FROM move_text)`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if !empty || rows != 0 {
		t.Fatalf("target after abort: empty=%v rows=%d", empty, rows)
	}
	// A new attempt into the same target works.
	m2, _ := runMove(t, f, OnlineMoveOptions{ChunkRows: 100})
	cutover(t, f, m2)
	compareMoveContents(t, f.src, f.pg)
	// A switch whose server never confirmed it still empties the target.
	if err := AbortOnlineMove(ctx, f.src, f.target, nil); err != nil {
		t.Fatal(err)
	}
	if empty, err := EmptyEtherSchema(ctx, f.pg); err != nil || !empty {
		t.Fatalf("target after undoing the switch: empty=%v err=%v", empty, err)
	}
	if fmt.Sprint(moveContents(t, f.src)) != fmt.Sprint(after) {
		t.Fatal("SQLite changed")
	}
	// Once confirmed, the target is the server's database: nothing undoes it.
	m3, _ := runMove(t, f, OnlineMoveOptions{ChunkRows: 100})
	cutover(t, f, m3)
	if err := ConfirmOnlineMove(ctx, f.pg); err != nil {
		t.Fatal(err)
	}
	if err := AbortOnlineMove(ctx, f.src, f.target, nil); err != nil {
		t.Fatal(err)
	}
	compareMoveContents(t, f.src, f.pg)
}

// The cutover's statements do not depend on the size of the tables.
func TestOnlineMoveCutoverIsConstant(t *testing.T) {
	statements := func(rows int) int {
		f := newMoveFixture(t, rows)
		m, _ := runMove(t, f, OnlineMoveOptions{ChunkRows: 500})
		// The same changes after the verification, at both sizes.
		for i := 1; i <= 20; i++ {
			if _, err := f.src.Exec(`UPDATE move_parent SET v=v+1 WHERE id=?`, i); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		report := cutover(t, f, m)
		compareMoveContents(t, f.src, f.pg)
		return report.Statements
	}
	small, large := statements(300), statements(3000)
	if small != large {
		t.Fatalf("cutover ran %d statements at 1x and %d at 10x", small, large)
	}
	t.Logf("cutover statements: %d at both sizes", small)
}

var _ = sync.Mutex{}

// Text PostgreSQL cannot hold is cleaned as a logical copy cleans it, in
// the copy and in the replay; the content check compares the cleaned rows.
// A key that would need cleaning stops the move with its table and row.
func TestOnlineMoveCleansTextAndRefusesUnstorableKeys(t *testing.T) {
	f := newMoveFixture(t, 50)
	ctx := context.Background()
	// SQL literals: Ether's own writes already clean bound text (text_values.go).
	if _, err := f.src.Exec(`UPDATE move_child SET val=CAST(X'610062' AS TEXT) WHERE pid=3`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.src.Exec(`UPDATE move_child SET val=CAST(X'61ff62' AS TEXT) WHERE pid=4`); err != nil {
		t.Fatal(err)
	}
	m, err := OpenOnlineMove(ctx, OnlineMoveOptions{Source: f.src, TargetURL: f.target, ChunkRows: 20, AfterChunk: func(table string, rows int64) error {
		if table == "move_parent" {
			// Changed during the copy: the replay cleans too.
			_, err := f.src.Exec(`UPDATE move_child SET val=CAST(X'630064' AS TEXT) WHERE pid=5`)
			return err
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	cutover(t, f, m)
	var a, b, c string
	if err := f.pg.QueryRow(`SELECT (SELECT val FROM move_child WHERE pid=3 AND k='a'), (SELECT val FROM move_child WHERE pid=4 AND k='a'), (SELECT val FROM move_child WHERE pid=5 AND k='a')`).Scan(&a, &b, &c); err != nil {
		t.Fatal(err)
	}
	if a != "ab" || b != "a�b" || c != "cd" {
		t.Fatalf("cleaned values: %q %q %q", a, b, c)
	}

	g := newMoveFixture(t, 20)
	if _, err := g.src.Exec(`INSERT INTO move_text(k,n) VALUES(CAST(X'626164ff6b6579' AS TEXT),1)`); err != nil {
		t.Fatal(err)
	}
	m2, err := OpenOnlineMove(ctx, OnlineMoveOptions{Source: g.src, TargetURL: g.target})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m2.Close)
	err = m2.Run(ctx)
	var value *CopyValueError
	if !errors.As(err, &value) || value.Table != "move_text" || value.Column != "k" {
		t.Fatalf("Run = %v, want a CopyValueError for move_text.k", err)
	}
	if err := m2.Abort(ctx); err != nil {
		t.Fatal(err)
	}
}

// Holding background writers stops a background write until the hold ends
// and lets a foreground write through meanwhile.
func TestHoldBackgroundWritersHoldsOnlyBackgroundWork(t *testing.T) {
	f := newMoveFixture(t, 10)
	ctx := context.Background()
	before := BackgroundHoldWaits(ctx, f.src)
	release := HoldBackgroundWriters(ctx, f.src)
	done := make(chan error, 1)
	go func() {
		_, err := f.src.ExecContext(WithSQLiteBackgroundWriter(ctx), `UPDATE move_parent SET v=v+1 WHERE id=1`)
		done <- err
	}()
	for BackgroundHoldWaits(ctx, f.src) == before {
		runtime.Gosched()
	}
	if _, err := f.src.ExecContext(ctx, `UPDATE move_parent SET v=v+1 WHERE id=2`); err != nil {
		t.Fatalf("foreground write during the hold: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("background write finished during the hold: %v", err)
	default:
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("background write after the hold: %v", err)
	}
}
