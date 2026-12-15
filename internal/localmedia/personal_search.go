package localmedia

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const personalSearchTable = "local_personal_search"

func personalSearchMigration(dialect store.Dialect) string {
	idType, collation := "INTEGER", "BINARY"
	if dialect == store.Postgres {
		idType, collation = "BIGINT", `"C"`
	}
	schema := fmt.Sprintf(`
	CREATE TABLE local_personal_search (
		key %[1]s PRIMARY KEY, library_id BIGINT NOT NULL, kind INTEGER NOT NULL, entry_id BIGINT NOT NULL,
		tag TEXT NOT NULL, folded TEXT COLLATE %[2]s NOT NULL, equal_fold TEXT COLLATE %[2]s NOT NULL,
		reversed TEXT COLLATE %[2]s NOT NULL, document TEXT NOT NULL,
		sort_asc TEXT NOT NULL, sort_desc TEXT NOT NULL, fold_desc TEXT NOT NULL
	);
	CREATE INDEX local_personal_search_prefix ON local_personal_search(library_id,kind,folded,key);
	CREATE INDEX local_personal_search_equal ON local_personal_search(library_id,kind,equal_fold,key);
	CREATE INDEX local_personal_search_suffix ON local_personal_search(library_id,kind,reversed,key);
	`, idType, collation)
	schema += personalRankTrigger(dialect, "local_personal", "DELETE", "search_delete",
		fmt.Sprintf("DELETE FROM local_personal_search WHERE key=OLD.file_id+%d;", rankVideoBase))
	schema += personalRankTrigger(dialect, "local_personal_folders", "DELETE", "search_delete",
		fmt.Sprintf("DELETE FROM local_personal_search WHERE key=OLD.id+%d;", rankFolderBase))
	if dialect == store.Postgres {
		return schema + `CREATE INDEX local_personal_search_trgm ON local_personal_search USING gin(to_tsvector('simple',document));`
	}
	return schema + `
	CREATE VIRTUAL TABLE local_personal_search_fts USING fts5(document,
		content='local_personal_search',content_rowid='key',tokenize='ascii',detail=none,columnsize=0);
	CREATE TRIGGER local_personal_search_fts_insert AFTER INSERT ON local_personal_search BEGIN
		INSERT INTO local_personal_search_fts(rowid,document) VALUES(NEW.key,NEW.document);
	END;
	CREATE TRIGGER local_personal_search_fts_delete AFTER DELETE ON local_personal_search BEGIN
		INSERT INTO local_personal_search_fts(local_personal_search_fts,rowid,document)
		VALUES('delete',OLD.key,OLD.document);
	END;
	CREATE TRIGGER local_personal_search_fts_update AFTER UPDATE OF document ON local_personal_search BEGIN
		INSERT INTO local_personal_search_fts(local_personal_search_fts,rowid,document)
		VALUES('delete',OLD.key,OLD.document);
		INSERT INTO local_personal_search_fts(rowid,document) VALUES(NEW.key,NEW.document);
	END;`
}

func personalSearchTag(library int64, kind int) string {
	return fmt.Sprintf("lib%016xkind%d", library, kind)
}

func personalReverse(s string) string {
	runes := []rune(s)
	for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
		runes[i], runes[j] = runes[j], runes[i]
	}
	return string(runes)
}

// strings.EqualFold compares each rune over its Unicode simple-fold cycle.
func personalEqualFold(s string) string {
	return strings.Map(func(r rune) rune {
		minimum := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			minimum = min(minimum, next)
		}
		return minimum
	}, s)
}

func personalShortToken(s string) string { return "z" + hex.EncodeToString([]byte(s)) + "q" }

// A term carries its library and kind, so the inverted index intersects
// postings for the requested scope before joining back to stored entries.
func personalSearchTerms(tag, title string, lengths []int) []string {
	runes := []rune(title)
	seen := make(map[string]bool)
	var terms []string
	for _, n := range lengths {
		for i := 0; i+n <= len(runes); i++ {
			part := string(runes[i : i+n])
			if !seen[part] {
				seen[part] = true
				terms = append(terms, tag+personalShortToken(part))
			}
		}
	}
	return terms
}

func personalDescendingHex(value string) string {
	b := []byte(hex.EncodeToString([]byte(value)))
	const digits = "fedcba9876543210"
	for i, c := range b {
		if c <= '9' {
			b[i] = digits[c-'0']
		} else {
			b[i] = digits[10+c-'a']
		}
	}
	return string(b)
}

func personalSearchArgs(library int64, kind int, id int64, title string) []any {
	key := id + rankVideoBase
	if kind == 0 {
		key = id + rankFolderBase
	}
	tag := personalSearchTag(library, kind)
	fold := strings.ToLower(title)
	document := strings.Join(personalSearchTerms(tag, fold, []int{1, 2, 3}), " ")
	sort := core.EffectiveSortTitle(title, fold)
	return []any{key, library, kind, id, tag, fold, personalEqualFold(title), personalReverse(fold), document,
		hex.EncodeToString([]byte(sort)), personalDescendingHex(sort), personalDescendingHex(fold)}
}

const personalSearchInsert = `INSERT INTO local_personal_search
	(key,library_id,kind,entry_id,tag,folded,equal_fold,reversed,document,sort_asc,sort_desc,fold_desc) VALUES`
const personalSearchValues = "(?,?,?,?,?,?,?,?,?,?,?,?)"
const personalSearchConflict = ` ON CONFLICT(key) DO UPDATE SET library_id=excluded.library_id,tag=excluded.tag,
	folded=excluded.folded,equal_fold=excluded.equal_fold,reversed=excluded.reversed,
	document=excluded.document,sort_asc=excluded.sort_asc,
	sort_desc=excluded.sort_desc,fold_desc=excluded.fold_desc
	WHERE local_personal_search.library_id<>excluded.library_id OR local_personal_search.folded<>excluded.folded
	OR local_personal_search.equal_fold<>excluded.equal_fold OR local_personal_search.sort_asc<>excluded.sort_asc`

type personalSearchKey struct {
	kind int
	id   int64
}

type personalSearchDocument struct {
	library int64
	title   string
}

type personalSearchBatch map[personalSearchKey]personalSearchDocument
type personalSearchContext struct{}

func (b personalSearchBatch) writeSearch(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	const columns = "key,library_id,kind,entry_id,tag,folded,equal_fold,reversed,document,sort_asc,sort_desc,fold_desc"
	batchSize, valuesRow := 100, personalSearchValues
	visible := `WHERE (d.kind=0 AND EXISTS(SELECT 1 FROM local_personal_folders f WHERE f.id=d.entry_id))
		OR (d.kind=1 AND EXISTS(SELECT 1 FROM local_personal p WHERE p.file_id=d.entry_id))`
	if dialect == store.Postgres {
		batchSize = 1000
		valuesRow = "(CAST(? AS BIGINT),CAST(? AS BIGINT),CAST(? AS INTEGER),CAST(? AS BIGINT),?,?,?,?,?,?,?,?)"
		// Keep existence checks tied to the staged key even on a large library.
		visible = `WHERE (d.kind=0 AND EXISTS(SELECT 1 FROM local_personal_folders f WHERE f.id=d.entry_id OFFSET 0))
			OR (d.kind=1 AND EXISTS(SELECT 1 FROM local_personal p WHERE p.file_id=d.entry_id OFFSET 0))`
	}
	args := make([]any, 0, min(len(b), batchSize)*12)
	insert := func() error {
		if len(args) == 0 {
			return nil
		}
		values := strings.TrimSuffix(strings.Repeat(valuesRow+",", len(args)/12), ",")
		// A file or folder can be removed again before the batch publishes.
		_, err := tx.ExecContext(ctx, "WITH docs("+columns+") AS (VALUES "+values+") "+
			"INSERT INTO local_personal_search("+columns+") SELECT "+columns+" FROM docs d "+visible+personalSearchConflict, args...)
		args = args[:0]
		return err
	}
	for key, doc := range b {
		args = append(args, personalSearchArgs(doc.library, key.kind, key.id, doc.title)...)
		if len(args) == batchSize*12 {
			if err := insert(); err != nil {
				return err
			}
		}
	}
	return insert()
}

func writePersonalSearch(ctx context.Context, tx *sql.Tx, library int64, kind int, id int64, title string) error {
	if batch, ok := ctx.Value(personalSearchContext{}).(personalSearchBatch); ok {
		batch[personalSearchKey{kind, id}] = personalSearchDocument{library, title}
		return nil
	}
	args := personalSearchArgs(library, kind, id, title)
	_, err := tx.ExecContext(ctx, personalSearchInsert+personalSearchValues+personalSearchConflict, args...)
	return err
}

// BackfillPersonalSearch builds the search projection for a migration or bulk fixture.
func BackfillPersonalSearch(ctx context.Context, tx *sql.Tx) error {
	for kind, source := range []struct{ table, id, title string }{
		{"local_personal_folders", "id", "name"}, {"local_personal", "file_id", "title"},
	} {
		var after int64
		query := "SELECT " + source.id + ",library_id," + source.title + " FROM " + source.table + " WHERE " + source.id + ">? ORDER BY " + source.id + " LIMIT 1000"
		for {
			type row struct {
				id, lib int64
				title   string
			}
			var batch []row
			rows, err := tx.QueryContext(ctx, query, after)
			if err != nil {
				return err
			}
			for rows.Next() {
				var r row
				if err := rows.Scan(&r.id, &r.lib, &r.title); err != nil {
					_ = rows.Close()
					return err
				}
				batch = append(batch, r)
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return err
			}
			const chunkSize = 100
			for start := 0; start < len(batch); start += chunkSize {
				chunk := batch[start:min(start+chunkSize, len(batch))]
				args := make([]any, 0, len(chunk)*12)
				for _, r := range chunk {
					args = append(args, personalSearchArgs(r.lib, kind, r.id, r.title)...)
					after = r.id
				}
				values := strings.TrimSuffix(strings.Repeat(personalSearchValues+",", len(chunk)), ",")
				if _, err := tx.ExecContext(ctx, personalSearchInsert+values+personalSearchConflict, args...); err != nil {
					return err
				}
			}
			if len(batch) < 1000 {
				break
			}
		}
	}
	return nil
}

func personalSearchPredicate(q PersonalBrowse) core.StringFilter {
	best := core.StringFilter{Op: "="}
	if strings.TrimSpace(q.Query) != "" {
		best.Value = q.Query
	}
	for _, f := range q.TitleFilters {
		if f.Value == "" {
			continue
		}
		switch f.Op {
		case "==":
			return f
		case "<=", ">=":
			best = f
		case "", "=":
			if best.Op == "=" && len(f.Value) > len(best.Value) {
				best = f
			}
		}
	}
	return best
}

func personalSearchNextPrefix(s string) string {
	runes := []rune(s)
	for i := len(runes) - 1; i >= 0; i-- {
		if runes[i] < utf8.MaxRune {
			runes[i]++
			if runes[i] == 0xd800 {
				runes[i] = 0xe000
			}
			return string(runes[:i+1])
		}
	}
	return ""
}

func personalSearchCandidate(dialect store.Dialect, library int64, kind int, f core.StringFilter) (string, []any) {
	if f.Value == "" || strings.IndexByte(f.Value, 0) >= 0 {
		return "", nil
	}
	needle := strings.ToLower(f.Value)
	head := "SELECT d.entry_id FROM local_personal_search d WHERE d.library_id=? AND d.kind=?"
	args := []any{library, kind}
	switch f.Op {
	case "==":
		return head + " AND d.equal_fold=?", append(args, personalEqualFold(f.Value))
	case "<=", ">=":
		column := "d.folded"
		if f.Op == ">=" {
			column = "d.reversed"
			needle = personalReverse(needle)
		}
		head += " AND " + column + ">=?"
		args = append(args, needle)
		if hi := personalSearchNextPrefix(needle); hi != "" {
			head += " AND " + column + "<?"
			args = append(args, hi)
		}
		return head, args
	default:
		tokens := personalSearchTerms(personalSearchTag(library, kind), needle, []int{min(3, utf8.RuneCountInString(needle))})
		if dialect == store.SQLite {
			head = "SELECT d.entry_id FROM local_personal_search_fts CROSS JOIN local_personal_search d " +
				"WHERE local_personal_search_fts MATCH ? AND d.key=local_personal_search_fts.rowid AND d.library_id=? AND d.kind=?"
			args = append([]any{strings.Join(tokens, " AND ")}, args...)
		} else {
			// The terms already include the scope. Keep the planner from
			// driving a scan from a nonselective library/kind B-tree.
			head = `SELECT d.entry_id FROM (
				SELECT entry_id,library_id,kind,folded FROM local_personal_search
				WHERE to_tsvector('simple',document) @@ to_tsquery('simple',?) OFFSET 0
			) d WHERE d.library_id=? AND d.kind=?`
			args = append([]any{strings.Join(tokens, " & ")}, args...)
		}
		return head + " AND " + store.Contains(dialect, "d.folded", "?"), append(args, needle)
	}
}
