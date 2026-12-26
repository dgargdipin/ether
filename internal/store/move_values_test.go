package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Values SQLite keeps and PostgreSQL rejects, in a primary key, a unique
// column, a JSON column read through a jsonb index, and the column types
// PostgreSQL narrows (int4, float4, boolean, timestamp).
func init() {
	Register("storenul", 1, `
CREATE TABLE storenul_items(id TEXT PRIMARY KEY, title TEXT NOT NULL, data TEXT NOT NULL DEFAULT '{}', raw BLOB, year INTEGER, score REAL, flag INTEGER, seen TIMESTAMP, rank REAL);
CREATE UNIQUE INDEX storenul_items_title ON storenul_items(title);
CREATE TABLE storenul_refs(k INTEGER PRIMARY KEY, item_id TEXT NOT NULL REFERENCES storenul_items(id));`)
	RegisterDialect("storenul", 1, Postgres, `
CREATE TABLE storenul_items(id TEXT PRIMARY KEY, title TEXT NOT NULL, data TEXT NOT NULL DEFAULT '{}', raw BYTEA, year INT4, score DOUBLE PRECISION, flag BOOLEAN, seen TIMESTAMP, rank FLOAT4);
CREATE UNIQUE INDEX storenul_items_title ON storenul_items(title);
CREATE INDEX storenul_items_data ON storenul_items(((data::jsonb)->>'k')) WHERE data LIKE '{%';
CREATE TABLE storenul_refs(k BIGINT PRIMARY KEY, item_id TEXT NOT NULL REFERENCES storenul_items(id));`)
}

// seedRejectedValues writes through SQL literals: the driver's write guard
// would clean bound arguments, and old servers had no guard.
func seedRejectedValues(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, q := range []string{
		// A NUL in the key, the unique title and a JSON escape. Once
		// converted its key equals the next row's, which was stored as-is
		// and wins; the reference follows the converted key.
		`INSERT INTO storenul_items(id, title, data) VALUES(CAST(X'610062' AS TEXT), CAST(X'416C70686100' AS TEXT), '{"k":"x\u0000y","n":1}')`,
		`INSERT INTO storenul_items(id, title, data) VALUES('ab', 'Beta', '{"k":"\\u0000 kept","n":2}')`,
		`INSERT INTO storenul_refs(k, item_id) VALUES(1, CAST(X'610062' AS TEXT))`,
		// A NUL only in the unique title: it collides with an earlier row.
		`INSERT INTO storenul_items(id, title) VALUES('c', 'Gamma')`,
		`INSERT INTO storenul_items(id, title) VALUES('d', CAST(X'47616D006D61' AS TEXT))`,
		// Invalid UTF-8 in the unique title, twice: both become "Caf�".
		`INSERT INTO storenul_items(id, title) VALUES('e', CAST(X'436166E9' AS TEXT))`,
		`INSERT INTO storenul_items(id, title) VALUES('f', CAST(X'436166FF' AS TEXT))`,
		// Text that is not JSON keeps a literal \u0000.
		`INSERT INTO storenul_items(id, title, data) VALUES('g', 'literal \u0000 text', 'not json \u0000')`,
		// Values whose meaning survives the stricter PostgreSQL types.
		`INSERT INTO storenul_items(id, title, raw, year, score, flag, seen, rank) VALUES('h', 'Numbers', 'text in a blob', 2024, '2.5', 1, 1700000000, 0.5)`,
		`INSERT INTO storenul_items(id, title, raw, year, score, flag, seen, rank) VALUES('i', 'Whole', X'00FF', 1999.0, 2.5, 0, '2024-05-06 07:08:09', 0.5)`,
		`INSERT INTO storenul_items(id, title, year) VALUES('j', 'Text year', '1984')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

type movedItem struct {
	title, data string
	raw         []byte
	year        sql.NullInt64
	score       sql.NullFloat64
	flag        sql.NullBool
	seen        sql.NullTime
	rank        sql.NullFloat64
}

func readMovedItems(t *testing.T, db *sql.DB) map[string]movedItem {
	t.Helper()
	pg := DialectOf(db) == Postgres
	flag, seen := `flag`, `seen`
	if !pg {
		flag, seen = `CASE WHEN flag IS NULL THEN NULL ELSE flag<>0 END`, `seen`
	}
	rows, err := db.Query(`SELECT id, title, data, raw, year, score, ` + flag + `, ` + seen + `, rank FROM storenul_items ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]movedItem{}
	for rows.Next() {
		var id string
		var it movedItem
		var seenAny any
		if err := rows.Scan(&id, &it.title, &it.data, &it.raw, &it.year, &it.score, &it.flag, &seenAny, &it.rank); err != nil {
			t.Fatal(err)
		}
		switch v := seenAny.(type) {
		case time.Time:
			it.seen = sql.NullTime{Time: v.UTC(), Valid: true}
		}
		out[id] = it
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func checkMovedItems(t *testing.T, dst *sql.DB) {
	t.Helper()
	got := readMovedItems(t, dst)
	wantIDs := []string{"ab", "c", "e", "g", "h", "i", "j"}
	if len(got) != len(wantIDs) {
		t.Fatalf("moved %d items, want %d: %v", len(got), len(wantIDs), got)
	}
	for _, id := range wantIDs {
		if _, ok := got[id]; !ok {
			t.Fatalf("item %q missing: %v", id, got)
		}
	}
	if it := got["ab"]; it.title != "Beta" || it.data != `{"k":"\\u0000 kept","n":2}` {
		t.Fatalf("the row stored without a NUL must win: %+v", it)
	}
	if it := got["c"]; it.title != "Gamma" {
		t.Fatalf("c = %+v", it)
	}
	if it := got["e"]; it.title != "Caf\uFFFD" {
		t.Fatalf("e title = %q", it.title)
	}
	if it := got["g"]; it.title != `literal \u0000 text` || it.data != `not json \u0000` {
		t.Fatalf("text that is not JSON changed: %+v", it)
	}
	h := got["h"]
	if !bytes.Equal(h.raw, []byte("text in a blob")) || h.score.Float64 != 2.5 {
		t.Fatalf("h raw/score = %q %+v", h.raw, h.score)
	}
	if DialectOf(dst) == Postgres {
		if h.year.Int64 != 2024 || !h.flag.Bool || !h.seen.Valid || h.seen.Time.Unix() != 1700000000 || h.rank.Float64 != 0.5 {
			t.Fatalf("h = %+v", h)
		}
		i := got["i"]
		if i.year.Int64 != 1999 || i.score.Float64 != 2.5 || i.flag.Bool || !i.flag.Valid || i.seen.Time.Format("2006-01-02 15:04:05") != "2024-05-06 07:08:09" || !bytes.Equal(i.raw, []byte{0, 0xff}) {
			t.Fatalf("i = %+v", i)
		}
		var hits int
		if err := dst.QueryRow(`SELECT COUNT(*) FROM storenul_items WHERE data LIKE '{%' AND (data::jsonb)->>'k' = 'xy' OR data LIKE '{%' AND (data::jsonb)->>'k' = '\u0000 kept'`).Scan(&hits); err != nil || hits != 1 {
			t.Fatalf("jsonb read = %d, %v", hits, err)
		}
	}
	if j := got["j"]; j.year.Int64 != 1984 {
		t.Fatalf("j year = %+v", j.year)
	}
	var ref string
	if err := dst.QueryRow(`SELECT item_id FROM storenul_refs WHERE k=1`).Scan(&ref); err != nil || ref != "ab" {
		t.Fatalf("reference = %q, %v", ref, err)
	}
}

func TestCopyLogicalConvertsValuesPostgresRejects(t *testing.T) {
	pgURL(t)
	for _, mode := range []struct {
		name string
		ctx  func(context.Context) context.Context
	}{
		{"stream", func(ctx context.Context) context.Context { return ctx }},
		{"fixture", WithDisposablePostgresCopy},
	} {
		t.Run(mode.name, func(t *testing.T) {
			src, dst := openSQLiteMemory(t), OpenTest(t)
			seedRejectedValues(t, src)
			var last CopyProgress
			if err := CopyLogical(mode.ctx(context.Background()), src, dst, func(p CopyProgress) {
				if p.Verifying {
					last = p
				}
			}); err != nil {
				t.Fatal(err)
			}
			checkMovedItems(t, dst)
			// a\0b, its JSON, its reference, two NUL titles, two UTF-8 titles.
			if last.Cleaned != 7 || last.Merged != 3 {
				t.Fatalf("reported %d cleaned values and %d merged rows, want 7 and 3", last.Cleaned, last.Merged)
			}
		})
	}
}

// A restore into SQLite converts NUL the same way, and merges the same rows.
func TestCopyLogicalConvertsValuesIntoSQLite(t *testing.T) {
	src, dst := openSQLiteMemory(t), openSQLiteMemory(t)
	seedRejectedValues(t, src)
	if err := CopyLogical(context.Background(), src, dst, nil); err != nil {
		t.Fatal(err)
	}
	checkMovedItems(t, dst)
}

// A dump written before export cleaned text still restores.
func TestImportLogicalCleansOlderDump(t *testing.T) {
	src := openSQLiteMemory(t)
	if _, err := src.Exec(`INSERT INTO storenul_items(id, title, data) VALUES('k', 'Kappa', '{"k":1}')`); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := ExportLogical(context.Background(), src, &buf); err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(buf.String(), `"Kappa"`, `"Kap\u0000pa"`, 1)
	old = strings.Replace(old, `"{\"k\":1}"`, `"{\"k\":\"\\u0000\"}"`, 1)
	if old == buf.String() {
		t.Fatal("dump did not hold the row")
	}
	dst := openSQLiteMemory(t)
	if err := ImportLogical(context.Background(), dst, strings.NewReader(old)); err != nil {
		t.Fatal(err)
	}
	var title, data string
	if err := dst.QueryRow(`SELECT title, data FROM storenul_items WHERE id='k'`).Scan(&title, &data); err != nil || title != "Kappa" || data != `{"k":""}` {
		t.Fatalf("restored %q %q, %v", title, data, err)
	}
}

func TestWriteGuardDropsNUL(t *testing.T) {
	db := OpenTest(t)
	type label string
	title := "Om\x00ega"
	if _, err := db.Exec(`INSERT INTO storenul_items(id, title, data) VALUES(?, ?, ?)`, label("o\x00"), &title, `{"k":"a\u0000b"}`); err != nil {
		t.Fatal(err)
	}
	var id, got, data string
	if err := db.QueryRow(`SELECT id, title, data FROM storenul_items WHERE id=?`, "o\x00").Scan(&id, &got, &data); err != nil {
		t.Fatal(err)
	}
	if id != "o" || got != "Omega" || data != `{"k":"ab"}` {
		t.Fatalf("stored %q %q %q", id, got, data)
	}
	if DialectOf(db) == Postgres {
		if _, err := db.Exec(`UPDATE storenul_items SET title=? WHERE id='o'`, "Om\xffega"); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT title FROM storenul_items WHERE id='o'`).Scan(&got); err != nil || got != "Om\uFFFDega" {
			t.Fatalf("title %q, %v", got, err)
		}
	}
}

func TestStorableText(t *testing.T) {
	for _, c := range []struct{ in, out string }{
		{"plain", "plain"},
		{"a\x00b", "ab"},
		{`{"a":"x\u0000y"}`, `{"a":"xy"}`},
		{`{"a":"x\\u0000y"}`, `{"a":"x\\u0000y"}`},
		{`{"a":"x\\\u0000y"}`, `{"a":"x\\y"}`},
		{`[1,"\u0000"]`, `[1,""]`},
		{`not {"json"} \u0000`, `not {"json"} \u0000`},
		{"bad \xff utf8", "bad \uFFFD utf8"},
	} {
		if got, _ := storableText(c.in, true); got != c.out {
			t.Errorf("storableText(%q) = %q, want %q", c.in, got, c.out)
		}
	}
}

func TestAttributeBatchErrorNamesRowAndColumn(t *testing.T) {
	cols := []restoreColumn{{name: "id", key: true}, {name: "title"}}
	args := []any{"a", "Alpha", "b", "Be\x00ta"}
	err := attributeBatchError(&pgconn.PgError{Code: "22021", Where: "unnamed portal parameter $4"}, "items", cols, args, 11)
	var ve *CopyValueError
	if !errors.As(err, &ve) || ve.Table != "items" || ve.Column != "title" || ve.Row != `id="b"` {
		t.Fatalf("err = %#v", err)
	}
	err = attributeBatchError(errors.New("failed to encode args[2]: too big"), "items", cols, args, 11)
	if !errors.As(err, &ve) || ve.Column != "id" || ve.Row != `id="b"` {
		t.Fatalf("err = %#v", err)
	}
	err = attributeBatchError(&pgconn.PgError{Code: "23505", Detail: "Key (title)=(Alpha) already exists."}, "items", cols, args, 11)
	if !errors.As(err, &ve) || ve.Column != "title" || ve.Row != "title=Alpha" {
		t.Fatalf("err = %#v", err)
	}
	err = attributeBatchError(errors.New("other"), "items", []restoreColumn{{name: "v"}}, []any{1, 2}, 11)
	if !errors.As(err, &ve) || ve.Row != "between row 11 and row 12" {
		t.Fatalf("err = %#v", err)
	}
}

// A failure the copy cannot convert names the table, column and row.
func TestCopyLogicalNamesFailingRow(t *testing.T) {
	pgURL(t)
	src, dst := openSQLiteMemory(t), OpenTest(t)
	if _, err := src.Exec(`INSERT INTO storenul_items(id, title) VALUES('z', 'Zeta')`); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Exec(`ALTER TABLE storenul_items ADD CONSTRAINT storenul_no_zeta CHECK (title <> 'Zeta')`); err != nil {
		t.Fatal(err)
	}
	err := CopyLogical(context.Background(), src, dst, nil)
	var ve *CopyValueError
	if !errors.As(err, &ve) || ve.Table != "storenul_items" || ve.Row != `id="z"` {
		t.Fatalf("err = %v", err)
	}
}

// A value PostgreSQL could only store by changing it stops the move and
// names the table, column and row; nothing is clamped, rounded or dropped.
func TestCopyLogicalStopsOnValuesItWouldChange(t *testing.T) {
	pgURL(t)
	for _, c := range []struct{ column, value, problem string }{
		{"year", "3000000000", "does not fit a 32-bit"},
		{"year", "1.5", "not a whole number"},
		{"year", "'19x'", "not a number"},
		{"score", "'abc'", "not a number"},
		{"rank", "1e300", "too large"},
		{"flag", "2", "not 0 or 1"},
		{"seen", "'last tuesday'", "not a time"},
	} {
		for _, mode := range []struct {
			name string
			ctx  func(context.Context) context.Context
		}{
			{"stream", func(ctx context.Context) context.Context { return ctx }},
			{"fixture", WithDisposablePostgresCopy},
		} {
			t.Run(c.column+"="+c.value+"/"+mode.name, func(t *testing.T) {
				src, dst := openSQLiteMemory(t), OpenTest(t)
				if _, err := src.Exec(`INSERT INTO storenul_items(id, title, ` + c.column + `) VALUES('bad', 'Bad', ` + c.value + `)`); err != nil {
					t.Fatal(err)
				}
				err := CopyLogical(mode.ctx(context.Background()), src, dst, nil)
				var ve *CopyValueError
				if !errors.As(err, &ve) || ve.Table != "storenul_items" || ve.Column != c.column || ve.Row != `id="bad"` || !strings.Contains(err.Error(), c.problem) {
					t.Fatalf("err = %v", err)
				}
				var n int
				if err := dst.QueryRow(`SELECT COUNT(*) FROM storenul_items`).Scan(&n); err != nil || n != 0 {
					t.Fatalf("a failed copy left %d rows (%v)", n, err)
				}
			})
		}
	}
}

// A restore into SQLite keeps what SQLite kept: only text is cleaned.
func TestRestoreIntoSQLiteKeepsLooseValues(t *testing.T) {
	src, dst := openSQLiteMemory(t), openSQLiteMemory(t)
	if _, err := src.Exec(`INSERT INTO storenul_items(id, title, year, score) VALUES('x', 'Loose', '19x', 1.5)`); err != nil {
		t.Fatal(err)
	}
	if err := CopyLogical(context.Background(), src, dst, nil); err != nil {
		t.Fatal(err)
	}
	var year any
	var score float64
	if err := dst.QueryRow(`SELECT year, score FROM storenul_items WHERE id='x'`).Scan(&year, &score); err != nil || year != "19x" || score != 1.5 {
		t.Fatalf("year %#v score %v, %v", year, score, err)
	}
}
