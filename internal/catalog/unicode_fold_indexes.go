package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"time"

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
// Each shadow column gets two plain built-in partial indexes built after
// startup (never in a blocking migration):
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
	{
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
	},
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

const (
	unicodeFoldReadyMetaKey = "unicode_fold_ready"
	unicodeFoldScanWindow   = 10000
	unicodeFoldBatchSize    = 500
)

// EnsureUnicodeFoldIndexes backfills SQLite folded shadow columns in small
// bounded batches and builds the plain partial indexes (benchmarks and tests;
// startFeatureWorkers and Maintain run it in the background on SQLite). Once
// ready, subsequent calls perform only an O(unfolded) index probe (< 0.2 ms
// when empty) to drain any non-ASCII rows written by older binaries or direct
// SQL. No-op on PostgreSQL.
func (c *Catalog) EnsureUnicodeFoldIndexes(ctx context.Context) error {
	return c.ensureUnicodeFoldIndexes(ctx)
}

func (c *Catalog) ensureUnicodeFoldIndexes(ctx context.Context) error {
	if store.DialectOf(c.db) == store.Postgres {
		return nil
	}
	c.schemaWorkMu.Lock()
	defer c.schemaWorkMu.Unlock()
	if c.tierSchemaPending(ctx) {
		return nil
	}
	ready := c.unicodeFoldIndexesReady.Load()
	if !ready && c.getMeta(ctx, unicodeFoldReadyMetaKey) == "1" {
		ready = true
		c.unicodeFoldIndexesReady.Store(true)
	}
	if ready {
		return c.drainUnfoldedFoldColumns(ctx)
	}

	started := time.Now()
	// Backfill catalog_titles (both title and original_title in one pass), then
	// build its plain partial indexes.
	if err := c.backfillTitlesFold(ctx); err != nil {
		return err
	}
	for _, spec := range sqliteUnicodeFoldColumns[:2] {
		if err := c.ensurePlainPartialIndexes(ctx, spec); err != nil {
			return err
		}
	}
	// Backfill each remaining table in small batches and build its indexes.
	for _, spec := range sqliteUnicodeFoldColumns[2:] {
		if err := c.backfillSingleColumnFold(ctx, spec); err != nil {
			return err
		}
		if err := c.ensurePlainPartialIndexes(ctx, spec); err != nil {
			return err
		}
	}
	// Drain any non-ASCII rows written concurrently during initial backfill.
	if err := c.drainUnfoldedFoldColumns(ctx); err != nil {
		return err
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES(?, '1') ON CONFLICT(k) DO UPDATE SET v=excluded.v`, unicodeFoldReadyMetaKey); err != nil {
		return err
	}
	c.unicodeFoldIndexesReady.Store(true)
	c.log.Info("catalog: unicode fold shadow columns and partial indexes ready", "columns", len(sqliteUnicodeFoldColumns), "took", time.Since(started).Round(time.Millisecond))
	return nil
}

func (c *Catalog) ensurePlainPartialIndexes(ctx context.Context, spec unicodeFoldColumn) error {
	for _, idx := range []struct{ name, ddl string }{
		{spec.foldIdx, spec.foldDDL},
		{spec.unfoldIdx, spec.unfoldDDL},
	} {
		if err := ctx.Err(); err != nil {
			return err
		}
		var exists int
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, idx.name).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		if err := store.CreateIndexAnalyzed(ctx, c.db, idx.name, idx.ddl); err != nil {
			return fmt.Errorf("catalog: build %s: %w", idx.name, err)
		}
	}
	return nil
}

type titleFoldPending struct {
	key       int64
	title     string
	titleFold any
	needTitle bool
	orig      string
	origFold  any
	needOrig  bool
}

func (c *Catalog) backfillTitlesFold(ctx context.Context) error {
	var nextKey sql.NullInt64
	if err := c.db.QueryRowContext(ctx, `SELECT MIN(key) FROM catalog_titles`).Scan(&nextKey); err != nil || !nextKey.Valid {
		return err
	}
	for nextKey.Valid {
		if err := ctx.Err(); err != nil {
			return err
		}
		lo := nextKey.Int64
		hi := lo + unicodeFoldScanWindow - 1
		if hi < lo {
			hi = math.MaxInt64
		}
		rows, err := c.db.QueryContext(ctx,
			`SELECT key, title, title_fold IS NULL, original_title, original_title_fold IS NULL FROM catalog_titles
			 WHERE key >= ? AND key <= ?
			   AND ((title_fold IS NULL AND title GLOB '`+store.SQLiteNonASCIIGlob+`')
			     OR (original_title_fold IS NULL AND original_title GLOB '`+store.SQLiteNonASCIIGlob+`'))
			 ORDER BY key`, lo, hi)
		if err != nil {
			return fmt.Errorf("catalog: scan catalog_titles fold: %w", err)
		}
		var pending []titleFoldPending
		for rows.Next() {
			var p titleFoldPending
			var titleNull, origNull bool
			if err := rows.Scan(&p.key, &p.title, &titleNull, &p.orig, &origNull); err != nil {
				rows.Close()
				return err
			}
			if titleNull && !store.IsASCII(p.title) {
				p.needTitle = true
				p.titleFold = strings.ToLower(p.title)
			}
			if origNull && !store.IsASCII(p.orig) {
				p.needOrig = true
				p.origFold = strings.ToLower(p.orig)
			}
			if p.needTitle || p.needOrig {
				pending = append(pending, p)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for start := 0; start < len(pending); start += unicodeFoldBatchSize {
			if err := c.writeTitleFoldBatch(ctx, pending[start:min(start+unicodeFoldBatchSize, len(pending))]); err != nil {
				return err
			}
		}
		if hi == math.MaxInt64 {
			break
		}
		nextKey = sql.NullInt64{}
		if err := c.db.QueryRowContext(ctx, `SELECT MIN(key) FROM catalog_titles WHERE key > ?`, hi).Scan(&nextKey); err != nil {
			return err
		}
	}
	return nil
}

func (c *Catalog) writeTitleFoldBatch(ctx context.Context, batch []titleFoldPending) error {
	if len(batch) == 0 {
		return nil
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmtBoth, err := tx.PrepareContext(ctx, `UPDATE catalog_titles SET title_fold=?, original_title_fold=? WHERE key=? AND title=? AND title_fold IS NULL AND original_title=? AND original_title_fold IS NULL`)
	if err != nil {
		return err
	}
	defer stmtBoth.Close()
	stmtTitle, err := tx.PrepareContext(ctx, `UPDATE catalog_titles SET title_fold=? WHERE key=? AND title=? AND title_fold IS NULL`)
	if err != nil {
		return err
	}
	defer stmtTitle.Close()
	stmtOrig, err := tx.PrepareContext(ctx, `UPDATE catalog_titles SET original_title_fold=? WHERE key=? AND original_title=? AND original_title_fold IS NULL`)
	if err != nil {
		return err
	}
	defer stmtOrig.Close()
	for _, p := range batch {
		switch {
		case p.needTitle && p.needOrig:
			if _, err := stmtBoth.ExecContext(ctx, p.titleFold, p.origFold, p.key, p.title, p.orig); err != nil {
				return err
			}
		case p.needTitle:
			if _, err := stmtTitle.ExecContext(ctx, p.titleFold, p.key, p.title); err != nil {
				return err
			}
		case p.needOrig:
			if _, err := stmtOrig.ExecContext(ctx, p.origFold, p.key, p.orig); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

type foldRowPending struct {
	id     int64
	raw    string
	folded string
}

func (c *Catalog) backfillSingleColumnFold(ctx context.Context, spec unicodeFoldColumn) error {
	if spec.pkKind == foldPKText {
		return c.backfillTextPKFold(ctx, spec)
	}
	var nextID sql.NullInt64
	if err := c.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT MIN(%s) FROM %s`, spec.pkCol, spec.table)).Scan(&nextID); err != nil || !nextID.Valid {
		return err
	}
	scanSQL := fmt.Sprintf(
		`SELECT %s, %s FROM %s WHERE %s >= ? AND %s <= ? AND %s IS NULL AND %s GLOB '%s' ORDER BY %s`,
		spec.pkCol, spec.col, spec.table, spec.pkCol, spec.pkCol, spec.foldCol, spec.col, store.SQLiteNonASCIIGlob, spec.pkCol,
	)
	nextSQL := fmt.Sprintf(`SELECT MIN(%s) FROM %s WHERE %s > ?`, spec.pkCol, spec.table, spec.pkCol)
	for nextID.Valid {
		if err := ctx.Err(); err != nil {
			return err
		}
		lo := nextID.Int64
		hi := lo + unicodeFoldScanWindow - 1
		if hi < lo {
			hi = math.MaxInt64
		}
		rows, err := c.db.QueryContext(ctx, scanSQL, lo, hi)
		if err != nil {
			return fmt.Errorf("catalog: scan %s.%s fold: %w", spec.table, spec.col, err)
		}
		var pending []foldRowPending
		for rows.Next() {
			var p foldRowPending
			if err := rows.Scan(&p.id, &p.raw); err != nil {
				rows.Close()
				return err
			}
			if !store.IsASCII(p.raw) {
				p.folded = strings.ToLower(p.raw)
				pending = append(pending, p)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for start := 0; start < len(pending); start += unicodeFoldBatchSize {
			if _, err := c.writeSingleFoldBatch(ctx, spec, pending[start:min(start+unicodeFoldBatchSize, len(pending))]); err != nil {
				return err
			}
		}
		if hi == math.MaxInt64 {
			break
		}
		nextID = sql.NullInt64{}
		if err := c.db.QueryRowContext(ctx, nextSQL, hi).Scan(&nextID); err != nil {
			return err
		}
	}
	return nil
}

func (c *Catalog) backfillTextPKFold(ctx context.Context, spec unicodeFoldColumn) error {
	var cursor string
	hasCursor := false
	firstSQL := fmt.Sprintf(`SELECT %s, %s IS NULL FROM %s ORDER BY %s LIMIT %d`, spec.col, spec.foldCol, spec.table, spec.col, unicodeFoldScanWindow)
	nextSQL := fmt.Sprintf(`SELECT %s, %s IS NULL FROM %s WHERE %s > ? ORDER BY %s LIMIT %d`, spec.col, spec.foldCol, spec.table, spec.col, spec.col, unicodeFoldScanWindow)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var (
			rows *sql.Rows
			err  error
		)
		if !hasCursor {
			rows, err = c.db.QueryContext(ctx, firstSQL)
		} else {
			rows, err = c.db.QueryContext(ctx, nextSQL, cursor)
		}
		if err != nil {
			return fmt.Errorf("catalog: scan %s.%s fold: %w", spec.table, spec.col, err)
		}
		var pending []foldRowPending
		count := 0
		for rows.Next() {
			var raw string
			var isNull bool
			if err := rows.Scan(&raw, &isNull); err != nil {
				rows.Close()
				return err
			}
			count++
			cursor = raw
			hasCursor = true
			if isNull && !store.IsASCII(raw) {
				pending = append(pending, foldRowPending{raw: raw, folded: strings.ToLower(raw)})
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for start := 0; start < len(pending); start += unicodeFoldBatchSize {
			if _, err := c.writeSingleFoldBatch(ctx, spec, pending[start:min(start+unicodeFoldBatchSize, len(pending))]); err != nil {
				return err
			}
		}
		if count < unicodeFoldScanWindow {
			return nil
		}
	}
}

func (c *Catalog) writeSingleFoldBatch(ctx context.Context, spec unicodeFoldColumn, batch []foldRowPending) (int64, error) {
	if len(batch) == 0 {
		return 0, nil
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var updateSQL string
	if spec.pkKind == foldPKText {
		updateSQL = fmt.Sprintf(`UPDATE %s SET %s=? WHERE %s=? AND %s IS NULL`, spec.table, spec.foldCol, spec.col, spec.foldCol)
	} else {
		updateSQL = fmt.Sprintf(`UPDATE %s SET %s=? WHERE %s=? AND %s=? AND %s IS NULL`, spec.table, spec.foldCol, spec.pkCol, spec.col, spec.foldCol)
	}
	stmt, err := tx.PrepareContext(ctx, updateSQL)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var updated int64
	for _, p := range batch {
		var (
			res sql.Result
			err error
		)
		if spec.pkKind == foldPKText {
			res, err = stmt.ExecContext(ctx, p.folded, p.raw)
		} else {
			res, err = stmt.ExecContext(ctx, p.folded, p.id, p.raw)
		}
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		updated += n
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return updated, nil
}

// drainUnfoldedFoldColumns folds any non-ASCII rows currently sitting in the
// *_unfolded partial indexes (for example rows written during a rollback to an
// older binary, via sqlite3 CLI, or via a non-bulk credit trigger). When every
// *_unfolded index is empty, each table does a single empty-index probe.
func (c *Catalog) drainUnfoldedFoldColumns(ctx context.Context) error {
	for _, spec := range sqliteUnicodeFoldColumns {
		var q string
		if spec.pkKind == foldPKText {
			q = fmt.Sprintf(
				`SELECT %s FROM %s WHERE %s IS NULL AND %s GLOB '%s' LIMIT %d`,
				spec.col, spec.table, spec.foldCol, spec.col, store.SQLiteNonASCIIGlob, unicodeFoldBatchSize,
			)
		} else {
			q = fmt.Sprintf(
				`SELECT %s, %s FROM %s WHERE %s IS NULL AND %s GLOB '%s' LIMIT %d`,
				spec.pkCol, spec.col, spec.table, spec.foldCol, spec.col, store.SQLiteNonASCIIGlob, unicodeFoldBatchSize,
			)
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			rows, err := c.db.QueryContext(ctx, q)
			if err != nil {
				return fmt.Errorf("catalog: drain %s.%s fold: %w", spec.table, spec.col, err)
			}
			var batch []foldRowPending
			for rows.Next() {
				var p foldRowPending
				if spec.pkKind == foldPKText {
					if err := rows.Scan(&p.raw); err != nil {
						rows.Close()
						return err
					}
				} else {
					if err := rows.Scan(&p.id, &p.raw); err != nil {
						rows.Close()
						return err
					}
				}
				if !store.IsASCII(p.raw) {
					p.folded = strings.ToLower(p.raw)
					batch = append(batch, p)
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			if len(batch) == 0 {
				break
			}
			updated, err := c.writeSingleFoldBatch(ctx, spec, batch)
			if err != nil {
				return err
			}
			if updated == 0 {
				break
			}
		}
	}
	return nil
}
