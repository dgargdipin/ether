package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// Rollback-safe SQLite Unicode case-folding:
//
// No schema object (column, index, trigger, view, or CHECK) may reference the
// app-registered unicode_lower() scalar function, because Ether's updater can
// roll back to an older release and operators can inspect or repair databases
// with the plain sqlite3 CLI. Instead, SQLite stores nullable Go-maintained
// folded shadow columns (<col>_fold) that are populated with strings.ToLower
// only for rows containing non-ASCII code points and left NULL for pure ASCII
// rows.
//
// A registered migration creates two plain built-in partial indexes for
// each shadow column:
//   - *_fold     (WHERE col_fold IS NOT NULL) — serves folded non-ASCII seeks
//   - *_unfolded (WHERE col_fold IS NULL AND col GLOB nonASCII) — empty once
//     backfilled, and catches any non-ASCII row written before backfill, by a
//     rolled-back older release, or via sqlite3 CLI so queries stay exact from
//     millisecond zero.
//
// Built-in UPDATE triggers clear col_fold to NULL whenever an older binary or
// CLI updates col without updating col_fold, preventing stale matches after
// rollback. PostgreSQL keeps its native Unicode LOWER() and makes no schema
// changes.

type foldPKKind uint8

const (
	foldPKInt       foldPKKind = iota // single INTEGER PRIMARY KEY (catalog_titles.key, catalog_person_names.person_tmdb)
	foldPKComposite                   // WITHOUT ROWID composite PRIMARY KEY (key, <col>)
	foldPKText                        // TEXT PRIMARY KEY (catalog_studio_names.studio)
)

type unicodeFoldColumn struct {
	table     string
	col       string
	foldCol   string
	pkCol     string // "key", "person_tmdb", or "studio"
	pkKind    foldPKKind
	foldIdx   string
	foldDDL   string
	unfoldIdx string
	unfoldDDL string
	legacyIdx string
	clearTrg  string
}

var sqliteKeywordFoldColumn = unicodeFoldColumn{
	table:     "catalog_keywords",
	col:       "keyword",
	foldCol:   "keyword_fold",
	pkCol:     "key",
	pkKind:    foldPKComposite,
	foldIdx:   "catalog_keywords_keyword_fold",
	foldDDL:   `CREATE INDEX IF NOT EXISTS catalog_keywords_keyword_fold ON catalog_keywords(keyword_fold, key) WHERE keyword_fold IS NOT NULL`,
	unfoldIdx: "catalog_keywords_keyword_unfolded",
	unfoldDDL: `CREATE INDEX IF NOT EXISTS catalog_keywords_keyword_unfolded ON catalog_keywords(keyword_fold, key) WHERE keyword_fold IS NULL AND keyword GLOB '` + store.SQLiteNonASCIIGlob + `'`,
	legacyIdx: "catalog_keywords_ulower",
	clearTrg:  "catalog_keywords_keyword_fold_clear",
}

var sqliteUnicodeFoldColumns = []unicodeFoldColumn{
	{
		table:     "catalog_titles",
		col:       "title",
		foldCol:   "title_fold",
		pkCol:     "key",
		pkKind:    foldPKInt,
		foldIdx:   "catalog_titles_title_fold",
		foldDDL:   `CREATE INDEX IF NOT EXISTS catalog_titles_title_fold ON catalog_titles(type, title_fold, year) WHERE title_fold IS NOT NULL`,
		unfoldIdx: "catalog_titles_title_unfolded",
		unfoldDDL: `CREATE INDEX IF NOT EXISTS catalog_titles_title_unfolded ON catalog_titles(title_fold, type, key) WHERE title_fold IS NULL AND title GLOB '` + store.SQLiteNonASCIIGlob + `'`,
		legacyIdx: "catalog_titles_ulower_title",
		clearTrg:  "catalog_titles_title_fold_clear",
	},
	{
		table:     "catalog_titles",
		col:       "original_title",
		foldCol:   "original_title_fold",
		pkCol:     "key",
		pkKind:    foldPKInt,
		foldIdx:   "catalog_titles_original_title_fold",
		foldDDL:   `CREATE INDEX IF NOT EXISTS catalog_titles_original_title_fold ON catalog_titles(type, original_title_fold, year) WHERE original_title_fold IS NOT NULL`,
		unfoldIdx: "catalog_titles_original_title_unfolded",
		unfoldDDL: `CREATE INDEX IF NOT EXISTS catalog_titles_original_title_unfolded ON catalog_titles(original_title_fold, type, key) WHERE original_title_fold IS NULL AND original_title GLOB '` + store.SQLiteNonASCIIGlob + `'`,
		legacyIdx: "catalog_titles_ulower_original",
		clearTrg:  "catalog_titles_original_title_fold_clear",
	},
	sqliteKeywordFoldColumn,
	{
		table:     "catalog_genres",
		col:       "genre",
		foldCol:   "genre_fold",
		pkCol:     "key",
		pkKind:    foldPKComposite,
		foldIdx:   "catalog_genres_genre_fold",
		foldDDL:   `CREATE INDEX IF NOT EXISTS catalog_genres_genre_fold ON catalog_genres(genre_fold, key) WHERE genre_fold IS NOT NULL`,
		unfoldIdx: "catalog_genres_genre_unfolded",
		unfoldDDL: `CREATE INDEX IF NOT EXISTS catalog_genres_genre_unfolded ON catalog_genres(genre_fold, key) WHERE genre_fold IS NULL AND genre GLOB '` + store.SQLiteNonASCIIGlob + `'`,
		legacyIdx: "catalog_genres_ulower",
		clearTrg:  "catalog_genres_genre_fold_clear",
	},
	{
		table:     "catalog_studios",
		col:       "studio",
		foldCol:   "studio_fold",
		pkCol:     "key",
		pkKind:    foldPKComposite,
		foldIdx:   "catalog_studios_studio_fold",
		foldDDL:   `CREATE INDEX IF NOT EXISTS catalog_studios_studio_fold ON catalog_studios(studio_fold, key) WHERE studio_fold IS NOT NULL`,
		unfoldIdx: "catalog_studios_studio_unfolded",
		unfoldDDL: `CREATE INDEX IF NOT EXISTS catalog_studios_studio_unfolded ON catalog_studios(studio_fold, key) WHERE studio_fold IS NULL AND studio GLOB '` + store.SQLiteNonASCIIGlob + `'`,
		legacyIdx: "catalog_studios_ulower",
		clearTrg:  "catalog_studios_studio_fold_clear",
	},
	{
		table:     "catalog_countries",
		col:       "country",
		foldCol:   "country_fold",
		pkCol:     "key",
		pkKind:    foldPKComposite,
		foldIdx:   "catalog_countries_country_fold",
		foldDDL:   `CREATE INDEX IF NOT EXISTS catalog_countries_country_fold ON catalog_countries(country_fold, key) WHERE country_fold IS NOT NULL`,
		unfoldIdx: "catalog_countries_country_unfolded",
		unfoldDDL: `CREATE INDEX IF NOT EXISTS catalog_countries_country_unfolded ON catalog_countries(country_fold, key) WHERE country_fold IS NULL AND country GLOB '` + store.SQLiteNonASCIIGlob + `'`,
		legacyIdx: "catalog_countries_ulower",
		clearTrg:  "catalog_countries_country_fold_clear",
	},
	{
		table:     "catalog_person_names",
		col:       "name",
		foldCol:   "name_fold",
		pkCol:     "person_tmdb",
		pkKind:    foldPKInt,
		foldIdx:   "catalog_person_names_name_fold",
		foldDDL:   `CREATE INDEX IF NOT EXISTS catalog_person_names_name_fold ON catalog_person_names(name_fold, person_tmdb) WHERE name_fold IS NOT NULL`,
		unfoldIdx: "catalog_person_names_name_unfolded",
		unfoldDDL: `CREATE INDEX IF NOT EXISTS catalog_person_names_name_unfolded ON catalog_person_names(name_fold, person_tmdb) WHERE name_fold IS NULL AND name GLOB '` + store.SQLiteNonASCIIGlob + `'`,
		legacyIdx: "catalog_person_names_ulower",
		clearTrg:  "catalog_person_names_name_fold_clear",
	},
	{
		table:     "catalog_studio_names",
		col:       "studio",
		foldCol:   "studio_fold",
		pkCol:     "studio",
		pkKind:    foldPKText,
		foldIdx:   "catalog_studio_names_studio_fold",
		foldDDL:   `CREATE INDEX IF NOT EXISTS catalog_studio_names_studio_fold ON catalog_studio_names(studio_fold, titles, studio) WHERE studio_fold IS NOT NULL`,
		unfoldIdx: "catalog_studio_names_studio_unfolded",
		unfoldDDL: `CREATE INDEX IF NOT EXISTS catalog_studio_names_studio_unfolded ON catalog_studio_names(studio_fold, studio) WHERE studio_fold IS NULL AND studio GLOB '` + store.SQLiteNonASCIIGlob + `'`,
		legacyIdx: "catalog_studio_names_ulower",
		clearTrg:  "catalog_studio_names_studio_fold_clear",
	},
}

func init() {
	for _, spec := range sqliteUnicodeFoldColumns {
		store.RegisterLocalColumn(spec.table, spec.foldCol)
	}
	store.RegisterAfter("catalog_unicode_fold", "catalog", "catalog_space", "catalog_bulk")
	store.Register("catalog_unicode_fold", 1, "SELECT 1;")
	store.RegisterDialect("catalog_unicode_fold", 1, store.Postgres, "SELECT 1;")
	store.RegisterSQLiteApply("catalog_unicode_fold", 1, applyCatalogUnicodeFoldSQLite)
	store.Register("catalog_unicode_fold", 3, "")
	store.RegisterSQLiteChunks("catalog_unicode_fold", 3, migrateUnicodeFoldPage)
	var legacy, folds strings.Builder
	for _, spec := range sqliteUnicodeFoldColumns {
		legacy.WriteString("DROP INDEX IF EXISTS " + spec.legacyIdx + ";\n")
		folds.WriteString(spec.foldDDL + ";\n" + spec.unfoldDDL + ";\n")
	}
	store.RegisterSQLiteSchemaChanges("catalog_unicode_fold", 1, legacy.String())
	store.RegisterSQLiteSchemaChanges("catalog_unicode_fold", 3, folds.String())
	store.RegisterRestore("catalog_unicode_fold", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreDialect(ctx) == store.Postgres {
				return nil
			}
			return foldUnicodeShadowsTx(ctx, tx)
		}, nil
	})
}

func sqliteTableHasColumn(ctx context.Context, tx *sql.Tx, table, col string) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?`, table, col).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func sqliteTableExists(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// applyCatalogUnicodeFoldSQLite runs O(1) metadata-only DDL during migration:
// adds nullable *_fold shadow columns, scopes facet UPDATE triggers to key+val
// so background fold backfills never churn tallies or genre pairs, propagates
// studio_fold into catalog_studio_names, and installs built-in invalidation
// triggers so writes from older binaries or sqlite3 CLI never leave stale folds.
func applyCatalogUnicodeFoldSQLite(ctx context.Context, tx *sql.Tx) error {
	for _, spec := range sqliteUnicodeFoldColumns {
		if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS `+spec.legacyIdx); err != nil {
			return err
		}
		has, err := sqliteTableHasColumn(ctx, tx, spec.table, spec.foldCol)
		if err != nil {
			return err
		}
		if !has {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE `+spec.table+` ADD COLUMN `+spec.foldCol+` TEXT`); err != nil {
				return err
			}
		}
	}
	// If an online tier swap already created catalog_titles_keep, add the new
	// nullable shadow columns there too so capture triggers stay aligned.
	if hasKeep, err := sqliteTableExists(ctx, tx, tierKeepTable); err != nil {
		return err
	} else if hasKeep {
		for _, col := range []string{"title_fold", "original_title_fold"} {
			has, err := sqliteTableHasColumn(ctx, tx, tierKeepTable, col)
			if err != nil {
				return err
			}
			if !has {
				if _, err := tx.ExecContext(ctx, `ALTER TABLE `+tierKeepTable+` ADD COLUMN `+col+` TEXT`); err != nil {
					return err
				}
			}
		}
	}

	genreDelta := func(alias, sign string) string {
		return `INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) SELECT t.type,` + alias + `genre,t.content_rating_rank,` + sign + ` FROM catalog_titles t WHERE t.key=` + alias + `key AND ` + alias + `genre<>'' AND ` + tallyMemberSQL("t.") + `;`
	}
	genrePairAdd := `INSERT INTO catalog_genre_pairs(a,b,key) SELECT NEW.genre,genre,NEW.key FROM catalog_genres WHERE key=NEW.key ON CONFLICT(a,b,key) DO NOTHING;
INSERT INTO catalog_genre_pairs(a,b,key) SELECT genre,NEW.genre,NEW.key FROM catalog_genres WHERE key=NEW.key AND genre<>NEW.genre ON CONFLICT(a,b,key) DO NOTHING;`
	genrePairRemove := `DELETE FROM catalog_genre_pairs WHERE key=OLD.key AND (a=OLD.genre OR b=OLD.genre);`
	pairDelta := func(facet, col, a, sign string) string {
		return `INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d) SELECT t.type,'` + facet + `',` + a + col + `,t.content_rating_rank,` + sign + ` FROM catalog_titles t WHERE t.key=` + a + `key AND ` + a + col + `<>'' AND ` + tallyMemberSQL("t.") + `;`
	}

	stmts := []string{
		// Narrow facet UPDATE triggers to key + value columns so background
		// backfill updates to *_fold never fire tally or genre-pair churn.
		`DROP TRIGGER IF EXISTS catalog_browse_tally_genre_update`,
		`CREATE TRIGGER catalog_browse_tally_genre_update AFTER UPDATE OF key, genre ON catalog_genres WHEN OLD.key IS NOT NEW.key OR OLD.genre IS NOT NEW.genre BEGIN ` + genreDelta("OLD.", "-1") + ` ` + genreDelta("NEW.", "1") + ` END`,
		`DROP TRIGGER IF EXISTS catalog_genre_pairs_update_before`,
		`CREATE TRIGGER catalog_genre_pairs_update_before BEFORE UPDATE OF key, genre ON catalog_genres WHEN OLD.key IS NOT NEW.key OR OLD.genre IS NOT NEW.genre BEGIN ` + genrePairRemove + ` END`,
		`DROP TRIGGER IF EXISTS catalog_genre_pairs_update_after`,
		`CREATE TRIGGER catalog_genre_pairs_update_after AFTER UPDATE OF key, genre ON catalog_genres WHEN OLD.key IS NOT NEW.key OR OLD.genre IS NOT NEW.genre BEGIN ` + genrePairAdd + ` END`,
		`DROP TRIGGER IF EXISTS catalog_facet_tally_country_update`,
		`CREATE TRIGGER catalog_facet_tally_country_update AFTER UPDATE OF key, country ON catalog_countries WHEN OLD.key IS NOT NEW.key OR OLD.country IS NOT NEW.country BEGIN ` + pairDelta("country", "country", "OLD.", "-1") + ` ` + pairDelta("country", "country", "NEW.", "1") + ` END`,
		`DROP TRIGGER IF EXISTS catalog_facet_tally_studio_update`,
		`CREATE TRIGGER catalog_facet_tally_studio_update AFTER UPDATE OF key, studio ON catalog_studios WHEN OLD.key IS NOT NEW.key OR OLD.studio IS NOT NEW.studio BEGIN ` + pairDelta("studio", "studio", "OLD.", "-1") + ` ` + pairDelta("studio", "studio", "NEW.", "1") + ` END`,

		// Propagate studio_fold into catalog_studio_names on insert/update.
		// On an update where studio_fold was not modified alongside studio (for
		// example from a rolled-back binary or sqlite3 CLI), pass NULL instead
		// of the stale previous studio_fold.
		`DROP TRIGGER IF EXISTS catalog_studio_names_insert`,
		`CREATE TRIGGER catalog_studio_names_insert AFTER INSERT ON catalog_studios BEGIN
 INSERT INTO catalog_studio_names(studio,titles,studio_fold) VALUES (NEW.studio,1,NEW.studio_fold)
 ON CONFLICT(studio) DO UPDATE SET titles=catalog_studio_names.titles+1,
  studio_fold=COALESCE(catalog_studio_names.studio_fold, excluded.studio_fold);
END`,
		`DROP TRIGGER IF EXISTS catalog_studio_names_update`,
		`CREATE TRIGGER catalog_studio_names_update AFTER UPDATE OF studio ON catalog_studios WHEN OLD.studio IS NOT NEW.studio BEGIN
 UPDATE catalog_studio_names SET titles=titles-1 WHERE studio=OLD.studio;
 DELETE FROM catalog_studio_names WHERE studio=OLD.studio AND titles<=0;
 INSERT INTO catalog_studio_names(studio,titles,studio_fold) VALUES (NEW.studio,1,CASE WHEN OLD.studio_fold IS NEW.studio_fold THEN NULL ELSE NEW.studio_fold END)
 ON CONFLICT(studio) DO UPDATE SET titles=catalog_studio_names.titles+1,
  studio_fold=COALESCE(catalog_studio_names.studio_fold, excluded.studio_fold);
END`,
	}

	// Built-in invalidation triggers: if a rolled-back binary or sqlite3 CLI
	// updates a source column without updating its *_fold shadow column, reset
	// *_fold to NULL so the row moves to the *_unfolded partial index and never
	// yields a stale match. Uses each table's real primary key so WITHOUT ROWID
	// join tables work cleanly.
	for _, spec := range sqliteUnicodeFoldColumns {
		var wherePK string
		switch spec.pkKind {
		case foldPKComposite:
			wherePK = fmt.Sprintf(`%s=NEW.%s AND %s=NEW.%s`, spec.pkCol, spec.pkCol, spec.col, spec.col)
		default:
			wherePK = fmt.Sprintf(`%s=NEW.%s`, spec.pkCol, spec.pkCol)
		}
		stmts = append(stmts,
			`DROP TRIGGER IF EXISTS `+spec.clearTrg,
			fmt.Sprintf(
				`CREATE TRIGGER %s AFTER UPDATE OF %s ON %s WHEN OLD.%s IS NOT NEW.%s AND OLD.%s IS NEW.%s AND NEW.%s IS NOT NULL BEGIN UPDATE %s SET %s=NULL WHERE %s; END`,
				spec.clearTrg, spec.col, spec.table,
				spec.col, spec.col,
				spec.foldCol, spec.foldCol, spec.foldCol,
				spec.table, spec.foldCol, wherePK,
			),
		)
	}

	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("catalog: unicode fold schema: %w (%.120s)", err, q)
		}
	}
	return nil
}

const unicodeFoldBatchSize = 500

func migrateUnicodeFoldIndex(ctx context.Context, tx *sql.Tx, spec unicodeFoldColumn, def tierIndexDef) error {
	meta := map[string]string{}
	rows, err := tx.QueryContext(ctx, `SELECT k,v FROM catalog_meta WHERE k IN (?,?)`, tierMetaPhase, tierMetaIndex)
	if err != nil {
		return err
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return err
		}
		meta[k] = v
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	phase, snapshot := meta[tierMetaPhase], meta[tierMetaIndex]
	// Preserve indexes if an interrupted tier swap already recorded the
	// definitions that it will carry across the table rename.
	pending := snapshot != "" && phase != "orphans" && phase != "swept"
	var saved []tierIndexDef
	known := map[string]bool{}
	var keep bool
	if pending {
		if err := json.Unmarshal([]byte(snapshot), &saved); err != nil {
			return err
		}
		for _, def := range saved {
			known[def.Name] = true
		}
		keep, err = sqliteTableExists(ctx, tx, tierKeepTable)
		if err != nil {
			return err
		}
	}
	// The index covers a table that already holds rows. An online upgrade
	// builds it, with its statistics, as a writer turn of its own that
	// nothing interrupts, and runs this chunk again; nothing has been
	// written in it yet.
	if err := buildUnicodeFoldIndex(ctx, tx, def.Name, def.SQL); err != nil {
		return err
	}
	if !pending || spec.table != "catalog_titles" {
		return nil
	}
	if !known[def.Name] {
		saved = append(saved, def)
		raw, err := json.Marshal(saved)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_meta SET v=? WHERE k=?`, string(raw), tierMetaIndex); err != nil {
			return err
		}
	}
	table := tierKeepTable
	if phase == "cleanup" {
		// The original name may still belong to the old table.
		var live bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name=? AND tbl_name='catalog_titles')`, def.Name).Scan(&live); err != nil {
			return err
		}
		if live {
			return nil
		}
		table = "catalog_titles"
	} else if !keep {
		return nil // tierPrepareCopy will apply the saved definitions
	}
	tempName := tierTempIndex + def.Name
	ddl, err := retargetIndex(def.SQL, tempName, table)
	if err != nil {
		return err
	}
	return buildUnicodeFoldIndex(ctx, tx, tempName, strings.Replace(ddl, "CREATE INDEX ", "CREATE INDEX IF NOT EXISTS ", 1))
}

// buildUnicodeFoldIndex creates one fold index if it is missing and analyses
// it when this transaction built it.
func buildUnicodeFoldIndex(ctx context.Context, tx *sql.Tx, name, ddl string) error {
	if exists, err := store.SQLiteIndexExists(ctx, tx, name); err != nil || exists {
		return err
	}
	if err := store.BuildSQLiteMigrationIndex(ctx, tx, store.SQLiteIndex{Name: name, DDL: ddl}); err != nil {
		return err
	}
	return analyzeUnicodeFoldIndex(ctx, tx, name)
}

func analyzeUnicodeFoldIndex(ctx context.Context, tx *sql.Tx, name string) error {
	hasStat1, err := sqliteTableExists(ctx, tx, "sqlite_stat1")
	if err != nil || !hasStat1 {
		return err
	}
	var limit int
	if err := tx.QueryRowContext(ctx, `PRAGMA analysis_limit`).Scan(&limit); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA analysis_limit=0`); err != nil {
		return err
	}
	_, analyzeErr := tx.ExecContext(ctx, `ANALYZE "`+strings.ReplaceAll(name, `"`, `""`)+`"`)
	_, restoreErr := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA analysis_limit=%d`, limit))
	if analyzeErr != nil {
		return analyzeErr
	}
	return restoreErr
}

type unicodeFoldCursor struct {
	Column, Index int
	Key           int64
	Value         string
	Started       bool
}

func migrateUnicodeFoldPage(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	var pos unicodeFoldCursor
	if cursor != "" {
		if err := json.Unmarshal([]byte(cursor), &pos); err != nil {
			return cursor, false, err
		}
	}
	if pos.Column < len(sqliteUnicodeFoldColumns) {
		if err := foldUnicodePage(ctx, tx, &pos); err != nil {
			return cursor, false, err
		}
	} else if pos.Index < 2*len(sqliteUnicodeFoldColumns) {
		spec := sqliteUnicodeFoldColumns[pos.Index/2]
		build := true
		if spec.table == sqliteKeywordFoldColumn.table {
			// Saved-keyword projection handles the first import without
			// these optional indexes. Leave an empty catalogue on that path.
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_keywords)`).Scan(&build); err != nil {
				return cursor, false, err
			}
		}
		def := tierIndexDef{Name: spec.foldIdx, SQL: spec.foldDDL}
		if pos.Index%2 != 0 {
			def = tierIndexDef{Name: spec.unfoldIdx, SQL: spec.unfoldDDL}
		}
		if build {
			if err := migrateUnicodeFoldIndex(ctx, tx, spec, def); err != nil {
				return cursor, false, err
			}
		}
		pos.Index++
	} else {
		return cursor, true, nil
	}
	raw, err := json.Marshal(pos)
	return string(raw), false, err
}

// buildDeferredKeywordFoldIndexes finishes the empty-store case in the
// existing maintenance pass, after imports have saved keywords. The partial
// unfolded index still covers writes made without a folded shadow value.
func (c *Catalog) buildDeferredKeywordFoldIndexes(ctx context.Context) error {
	db := store.WorkDB(ctx, c.db)
	if store.DialectOf(db) != store.SQLite {
		return nil
	}
	spec := sqliteKeywordFoldColumn
	for _, def := range []tierIndexDef{{Name: spec.foldIdx, SQL: spec.foldDDL}, {Name: spec.unfoldIdx, SQL: spec.unfoldDDL}} {
		var build bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_keywords)
			AND NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='index' AND name=?)`, def.Name).Scan(&build); err != nil {
			return err
		}
		if build {
			if err := store.CreateIndexAnalyzed(ctx, db, def.Name, def.SQL); err != nil {
				return fmt.Errorf("catalog: build %s: %w", def.Name, err)
			}
		}
	}
	return nil
}

// Advance by physical keys, including rows that need no change, so the
// first scan is bounded even before any of the partial indexes exist.
func foldUnicodePage(ctx context.Context, tx *sql.Tx, pos *unicodeFoldCursor) error {
	spec := sqliteUnicodeFoldColumns[pos.Column]
	key, cols := spec.pkCol, spec.pkCol+","+spec.col
	var after string
	var args []any
	switch spec.pkKind {
	case foldPKText:
		cols = spec.col
		if pos.Started {
			after, args = " WHERE "+key+">?", []any{pos.Value}
		}
	case foldPKComposite:
		key = cols
		if pos.Started {
			after, args = " WHERE ("+key+")>(?,?)", []any{pos.Key, pos.Value}
		}
	default:
		if pos.Started {
			after, args = " WHERE "+key+">?", []any{pos.Key}
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+cols+","+spec.foldCol+
		" IS NULL FROM "+spec.table+after+" ORDER BY "+key+" LIMIT ?", append(args, unicodeFoldBatchSize)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var values []string
	var updates []any
	var n int
	for rows.Next() {
		var missing bool
		if spec.pkKind == foldPKText {
			err = rows.Scan(&pos.Value, &missing)
		} else {
			err = rows.Scan(&pos.Key, &pos.Value, &missing)
		}
		if err != nil {
			return err
		}
		n++
		if missing && !store.IsASCII(pos.Value) {
			values = append(values, "(?,?,?)")
			updates = append(updates, pos.Key, pos.Value, strings.ToLower(pos.Value))
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if len(values) > 0 {
		match := "p.source=t." + spec.col
		if spec.pkKind != foldPKText {
			match += " AND p.k=t." + spec.pkCol
		}
		if _, err := tx.ExecContext(ctx, "WITH page(k,source,folded) AS (VALUES "+strings.Join(values, ",")+") UPDATE "+spec.table+
			" AS t SET "+spec.foldCol+"=p.folded FROM page p WHERE "+match+" AND t."+spec.foldCol+" IS NULL", updates...); err != nil {
			return err
		}
	}
	if n < unicodeFoldBatchSize {
		pos.Column++
		pos.Key, pos.Value, pos.Started = 0, "", false
	} else {
		pos.Started = true
	}
	return nil
}

func foldUnicodeShadowsTx(ctx context.Context, tx *sql.Tx) error {
	var pos unicodeFoldCursor
	for pos.Column < len(sqliteUnicodeFoldColumns) {
		if err := foldUnicodePage(ctx, tx, &pos); err != nil {
			return err
		}
	}
	return nil
}
