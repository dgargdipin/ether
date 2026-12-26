package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Filling the stored search index of an existing SQLite library.
//
// The postings are clustered by gram and the titles are read by key, so a fill
// in batches of titles writes the whole index again for every batch. This one
// writes it once (store.SQLiteSideFile), in stages:
//
//   - clear drops what an earlier fill left.
//   - begin says that nothing is stored: it puts empty tables in the live
//     ones' place, for the stage "replaced" to drop those, and sets the checkpoint
//     (catalog_search_lexicon_progress) to the first title. It creates the
//     new tables beside the live ones and starts noting every title and
//     franchise a client changes from then on.
//   - names stores the names of the titles in key order, which is the order of
//     every index on them.
//   - compute works out the postings, the frequency of each gram and the
//     spellings and sorts them in a side file. Nobody waits for that.
//   - append appends them to the new tables in short turns. The postings' one
//     index is a table of its own until it is full (store.SQLiteIndexAsTable).
//   - exchange puts the new tables in the live ones' place in one short
//     transaction.
//   - finish rebuilds the titles that changed meanwhile, a batch per turn, and
//     then moves the checkpoint.
//
// Until the checkpoint says that the fill is complete, searches are answered as
// before the upgrade. There is one rule for a fill that stops before that,
// wherever it stops and however the server starts again: it is started over.
// Nothing it computed is used again, so nothing has to prove which library, or
// which release's fill, it came from. An offline upgrade runs the same fill,
// from its beginning to its end.
const (
	fillPostings    = "catalog_search_postings_fill"
	fillEntries     = "catalog_search_entries_fill"
	fillFrequency   = "catalog_search_frequency_fill"
	fillSpellings   = "catalog_search_spellings_fill"
	fillChanged     = "catalog_search_fill_changed"
	fillOld         = "_old" // what begin renames a live table to
	fillLiveEntry   = "catalog_search_postings_live"
	fillEntry       = "catalog_search_postings_entry"
	fillTitleBatch  = 20_000
	fillAppendBatch = 50_000
)

const sqliteFillStopNoting = `
DROP TRIGGER IF EXISTS catalog_search_fill_queued;
DROP TRIGGER IF EXISTS catalog_search_fill_requeued;
DROP TRIGGER IF EXISTS catalog_search_fill_title_deleted;
DROP TRIGGER IF EXISTS catalog_search_fill_franchise_deleted;
DROP TRIGGER IF EXISTS catalog_search_fill_alias_added;
DROP TRIGGER IF EXISTS catalog_search_fill_alias_moved;
`

// sqliteFillAbandon removes what a fill that did not reach its end left.
const sqliteFillAbandon = sqliteFillStopNoting + `
DROP TABLE IF EXISTS ` + fillPostings + `;
DROP TABLE IF EXISTS ` + fillEntries + `;
DROP TABLE IF EXISTS ` + fillFrequency + `;
DROP TABLE IF EXISTS ` + fillSpellings + `;
DROP TABLE IF EXISTS ` + fillChanged + `;
DROP TABLE IF EXISTS catalog_search_postings` + fillOld + `;
DROP TABLE IF EXISTS catalog_search_frequency` + fillOld + `;
DROP TABLE IF EXISTS catalog_search_spellings` + fillOld + `;
`

// The tables above that can be large: the live ones that begin replaced, and
// those of a fill. fillChanged is not one: it says that a fill did not finish.
var (
	fillReplaced = []string{"catalog_search_postings" + fillOld, "catalog_search_frequency" + fillOld, "catalog_search_spellings" + fillOld}
	fillTables   = []string{fillPostings, fillEntries, fillFrequency, fillSpellings}
)

// sqliteFillEmpty empties the live tables and the checkpoint. Clients' writes go
// on maintaining the tables, so that every trigger and every commit work finds
// what it expects. The tables they replace get other names, for the stage
// "replaced" to drop.
func sqliteFillEmpty() string {
	return postingsDropTriggers + `
DROP INDEX IF EXISTS ` + fillLiveEntry + `; -- of a fill that stopped: the empty table needs the name
ALTER TABLE catalog_search_postings RENAME TO catalog_search_postings` + fillOld + `;
ALTER TABLE catalog_search_frequency RENAME TO catalog_search_frequency` + fillOld + `;
ALTER TABLE catalog_search_spellings RENAME TO catalog_search_spellings` + fillOld + `;
` + sqliteSearchPostingTable("catalog_search_postings", fillLiveEntry) + storedSearchPostingSchema(store.SQLite) + sqliteStoredPostingTriggers + `
UPDATE catalog_search_lexicon_progress SET last_key=0,pending=1 WHERE id=1;
`
}

func sqliteFillBegin() string {
	note := func(kind, key string) string {
		return "INSERT INTO " + fillChanged + "(kind,key) VALUES(" + kind + "," + key + ") ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;"
	}
	return sqliteFillAbandon + sqliteFillEmpty() + `
CREATE TABLE ` + fillPostings + sqliteSearchPostingColumns + `
` + store.SQLiteIndexAsTable(fillEntries, "key BIGINT NOT NULL,gram TEXT NOT NULL,tier INTEGER NOT NULL,impact INTEGER NOT NULL", "key,gram") + `
CREATE TABLE ` + fillFrequency + searchFrequencyColumns + ` WITHOUT ROWID;
CREATE TABLE ` + fillSpellings + searchSpellingColumns + ` WITHOUT ROWID;
CREATE TABLE ` + fillChanged + `(kind TEXT NOT NULL, key INTEGER NOT NULL, PRIMARY KEY(kind,key)) WITHOUT ROWID;
CREATE TRIGGER catalog_search_fill_queued AFTER INSERT ON catalog_search_pending BEGIN ` + note("NEW.kind", "NEW.key") + ` END;
CREATE TRIGGER catalog_search_fill_requeued AFTER UPDATE ON catalog_search_pending BEGIN ` + note("NEW.kind", "NEW.key") + ` END;
CREATE TRIGGER catalog_search_fill_title_deleted AFTER DELETE ON catalog_titles BEGIN ` + note("'title'", "OLD.key") + ` END;
CREATE TRIGGER catalog_search_fill_franchise_deleted AFTER DELETE ON catalog_franchises BEGIN ` + note("'franchise'", "OLD.collection_id") + ` END;
CREATE TRIGGER catalog_search_fill_alias_added AFTER INSERT ON catalog_identity_alias BEGIN ` + note("'title'", "NEW.old_key") + ` END;
CREATE TRIGGER catalog_search_fill_alias_moved AFTER UPDATE OF old_key ON catalog_identity_alias BEGIN ` + note("'title'", "NEW.old_key") + note("'title'", "OLD.old_key") + ` END;
`
}

func init() {
	for _, table := range slices.Concat([]string{fillChanged}, fillReplaced, fillTables) {
		store.RegisterLocalTable(table)
	}
}

// storedFill is a run of the online fill of catalog_stored_search_lexicon/1.
type storedFill struct {
	c     *Catalog
	db    *sql.DB
	side  *store.SQLiteSideFile
	stage int
	// through is the last title there was when the fill began. Later ones
	// are changes, which finish stores.
	through int64
	// next is the stage's step function; a stage sets it when it begins.
	next func(context.Context) (bool, error)
}

func (c *Catalog) beginStoredFill(db *sql.DB) store.SQLiteFill { return &storedFill{c: c, db: db} }

func (f *storedFill) Close() error {
	if f.side == nil {
		return nil
	}
	return f.side.Close()
}

// Abandon is store.SQLiteSideFile.Abandon.
func (f *storedFill) Abandon() {
	if f.side != nil {
		f.side.Abandon()
	}
}

func (f *storedFill) Next(ctx context.Context) (done bool, err error) {
	stages := []struct {
		name  string
		begin func() func(context.Context) (bool, error)
	}{
		{"clear", f.clear(fillReplaced, fillTables)}, {"begin", f.begin}, {"replaced", f.clear(fillReplaced)}, {"names", f.names}, {"compute", f.compute}, {"append", f.append},
		{"exchange", f.exchange}, {"finish", f.finish},
	}
	stage := stages[f.stage]
	if f.next == nil {
		f.next = stage.begin()
	}
	done, err = f.next(ctx)
	if errors.Is(err, store.ErrNoSideFile) || errors.Is(err, errStoredFillComplete) {
		return true, nil // The chunks do the work, or find it done.
	}
	if err != nil {
		return false, fmt.Errorf("stored search %s: %w", stage.name, err)
	}
	if after := f.c.fillSliceDone; after != nil {
		if err := after(stage.name, done); err != nil {
			return false, err
		}
	}
	if !done {
		return false, nil
	}
	f.next = nil
	f.stage++
	return f.stage == len(stages), nil
}

var errStoredFillComplete = errors.New("the stored search index is complete")

func (f *storedFill) clear(tables ...[]string) func() func(context.Context) (bool, error) {
	drop := func(ctx context.Context) (bool, error) {
		return store.DropSQLiteTablesTurn(ctx, f.db, slices.Concat(tables...)...)
	}
	return func() func(context.Context) (bool, error) { return drop }
}

func (f *storedFill) begin() func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		side, err := store.OpenSQLiteSideFile(ctx, f.db)
		if err != nil {
			return false, err
		}
		f.side = side
		defer side.Detach() // It replaces tables.
		return side.Turn(ctx, func(ctx context.Context, tx *sql.Tx) (bool, error) {
			// A run of an earlier beta may have a cursor and an older
			// schema: complete it first, as the first chunk would.
			if _, err := tx.ExecContext(ctx, storedLexiconSchema+storedLexiconCovering+
				"CREATE TABLE IF NOT EXISTS catalog_search_postings"+sqliteSearchPostingColumns+storedSearchPostingSchema(store.SQLite)); err != nil {
				return false, err
			}
			var pending int
			if err := tx.QueryRowContext(ctx, `SELECT pending FROM catalog_search_lexicon_progress WHERE id=1`).Scan(&pending); err != nil {
				return false, err
			}
			if pending != 1 {
				return false, errStoredFillComplete
			}
			if err := ensureSQLiteStoredLexiconSchema(ctx, tx); err != nil {
				return false, err
			}
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(key),0) FROM catalog_titles`).Scan(&f.through); err != nil {
				return false, err
			}
			return true, renameInPlace(ctx, tx, sqliteFillBegin())
		})
	}
}

func (f *storedFill) names() func(context.Context) (bool, error) {
	var pace store.SQLiteTurnPace
	last := core.RatingKey(0)
	return func(ctx context.Context) (done bool, err error) {
		err = store.RunChunkTx(ctx, f.db, func(tx *sql.Tx) error {
			done, err = pace.Step(func(ctx context.Context, tx *sql.Tx) (bool, error) {
				var high core.RatingKey
				if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(key),0) FROM (SELECT key FROM catalog_titles WHERE key>? AND key<=? ORDER BY key LIMIT ?)`,
					last, f.through, store.ChunkRows(ctx, fillTitleBatch)).Scan(&high); err != nil || high == 0 {
					return high == 0, err
				}
				for _, statement := range []string{f.c.sqliteBatchLexemeInsert(), storedFranchiseMembers} {
					if _, err := tx.ExecContext(ctx, statement, last, high); err != nil {
						return false, err
					}
				}
				last = high
				return false, nil
			})(ctx, tx)
			return err
		})
		return done, err
	}
}

// compute leaves the sorted rows of the three tables in the side file.
func (f *storedFill) compute() func(context.Context) (bool, error) {
	const columns = "gram,key,tier,kind,year,undated,band,impact"
	// rows is in the order of the postings' index: the keys are read in order.
	batch := `INSERT INTO rows(` + columns + `) SELECT ` + columns + ` FROM (` + f.c.sqliteBoundedPostingsSQL(">? AND n.key<=?", false) +
		` UNION ALL ` + f.c.sqliteBoundedPostingsSQL(">? AND n.key<=?", true) + `) ORDER BY key,gram`
	last, computed := int64(-1), false
	sorts := []string{
		`CREATE TABLE postings AS SELECT gram,tier,impact,key,kind,year,undated,band FROM rows ORDER BY gram,tier,impact DESC,key`,
		// What catalog_search_postings_insert counts.
		`CREATE TABLE frequency AS SELECT gram,COUNT(*) AS documents,
 SUM(kind='movie') AS movies,SUM(kind='show') AS shows,SUM(kind='season') AS seasons,SUM(kind='episode') AS episodes,
 SUM(CASE WHEN kind='movie' THEN undated ELSE 0 END) AS undated_movies,SUM(CASE WHEN kind='show' THEN undated ELSE 0 END) AS undated_shows
 FROM postings GROUP BY gram ORDER BY gram`,
		// What catalog_search_spellings_insert stores.
		`CREATE TABLE spellings AS SELECT DISTINCT s.value AS signature,substr(f.gram,3) AS word
 FROM frequency f CROSS JOIN json_each(ether_lexeme_signatures(substr(f.gram,3))) AS s
 WHERE substr(f.gram,1,2)='v:' AND length(f.gram) BETWEEN 5 AND 22 ORDER BY 1,2`,
	}
	return func(ctx context.Context) (bool, error) {
		switch {
		case last < 0:
			last = 0
			return false, f.side.Exec(ctx, `CREATE TABLE rows(`+columns+`)`)
		case !computed:
			var high int64
			if err := f.side.QueryRow(ctx, `SELECT COALESCE(MAX(key),0) FROM (SELECT key FROM live.catalog_titles WHERE key>? AND key<=? ORDER BY key LIMIT ?)`,
				last, f.through, fillTitleBatch).Scan(&high); err != nil {
				return false, err
			}
			after, franchises := last, high
			if computed = high == 0; computed {
				// What is left is franchises, whose keys are their own.
				high, franchises = f.through, math.MaxInt64
			}
			last = high
			return false, f.side.Exec(ctx, batch, after, high, after, franchises)
		}
		statement := sorts[0]
		sorts = sorts[1:]
		return len(sorts) == 0, f.side.Exec(ctx, statement)
	}
}

func (f *storedFill) append() func(context.Context) (bool, error) {
	type appended struct{ into, columns, from string }
	tables := []appended{
		{fillPostings, "gram,tier,impact,key,kind,year,undated,band", "postings"},
		{fillEntries, "key,gram,tier,impact", "rows"},
		{fillFrequency, "gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows", "frequency"},
		{fillSpellings, "signature,word", "spellings"},
	}
	var pace store.SQLiteTurnPace
	last, total := int64(0), int64(-1)
	return func(ctx context.Context) (bool, error) {
		table := tables[0]
		if total < 0 {
			if err := f.side.QueryRow(ctx, "SELECT COALESCE(MAX(rowid),0) FROM "+table.from).Scan(&total); err != nil {
				return false, err
			}
		}
		done, err := f.side.Turn(ctx, pace.Step(func(ctx context.Context, tx *sql.Tx) (bool, error) {
			high := last + int64(store.ChunkRows(ctx, fillAppendBatch))
			if _, err := tx.ExecContext(ctx, "INSERT INTO "+table.into+"("+table.columns+") SELECT "+table.columns+
				" FROM side."+table.from+" WHERE rowid>? AND rowid<=? ORDER BY rowid", last, high); err != nil {
				return false, err
			}
			last = high
			return last >= total, nil
		}))
		if err != nil || !done {
			return false, err
		}
		tables = tables[1:]
		last, total, pace = 0, -1, store.SQLiteTurnPace{}
		return len(tables) == 0, nil
	}
}

func (f *storedFill) exchange() func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		stats, err := filledPostingsStatistics(ctx, f.side)
		if err != nil {
			return false, err
		}
		return f.side.Turn(ctx, func(ctx context.Context, tx *sql.Tx) (bool, error) {
			if err := store.AdoptSQLiteIndex(ctx, tx, fillEntries, store.SQLiteIndex{Name: fillEntry,
				DDL: "CREATE UNIQUE INDEX " + fillEntry + " ON " + fillPostings + "(key,gram)"}); err != nil {
				return false, err
			}
			script := sqliteFillStopNoting
			for _, name := range []string{"catalog_search_postings", "catalog_search_frequency", "catalog_search_spellings"} {
				script += "\nDROP TABLE " + name + ";\nALTER TABLE " + name + "_fill RENAME TO " + name + ";"
			}
			if err := renameInPlace(ctx, tx, script+sqliteStoredPostingTriggers); err != nil {
				return false, err
			}
			return true, installSearchStatistics(ctx, tx, stats)
		})
	}
}

// renameInPlace runs a script that drops and renames tables which the
// triggers of other tables name: they name the tables of those names after it
// (exchangeSQLitePostings).
func renameInPlace(ctx context.Context, tx *sql.Tx, script string) (err error) {
	var legacy int
	if err := tx.QueryRowContext(ctx, `PRAGMA legacy_alter_table`).Scan(&legacy); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA legacy_alter_table=ON`); err != nil {
		return err
	}
	defer func() {
		if _, rerr := tx.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf(`PRAGMA legacy_alter_table=%d`, legacy)); err == nil {
			err = rerr
		}
	}()
	_, err = tx.ExecContext(ctx, script)
	return err
}

// finish queues what changed during the fill, a batch per turn. Queueing a key
// rebuilds its rows when the turn commits (drainSQLiteSearchQueue).
func (f *storedFill) finish() func(context.Context) (bool, error) {
	const batch = "SELECT kind,key FROM " + fillChanged + " ORDER BY kind,key LIMIT ?"
	return func(ctx context.Context) (done bool, err error) {
		err = store.RunChunkTx(ctx, f.db, func(tx *sql.Tx) error {
			queued, err := tx.ExecContext(ctx, `INSERT INTO catalog_search_pending(kind,key) SELECT kind,key FROM (`+batch+
				`) WHERE true ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key`, storedLexiconBatch)
			if err != nil {
				return err
			}
			if n, err := queued.RowsAffected(); err != nil || n != 0 {
				_, err := tx.ExecContext(ctx, `DELETE FROM `+fillChanged+` WHERE (kind,key) IN (`+batch+`)`, storedLexiconBatch)
				return err
			}
			done = true
			_, err = tx.ExecContext(ctx, `DROP TABLE `+fillChanged+`;
UPDATE catalog_search_lexicon_progress SET last_key=(SELECT COALESCE(MAX(key),0) FROM catalog_titles),pending=0 WHERE id=1`)
			return err
		})
		return done && err == nil, err
	}
}

type searchStatistic struct{ table, index, stat string }

// filledPostingsStatistics is what ANALYZE would say of the new tables, from
// counts the side file already has: rows per gram and per title. A tier holds
// about half of a gram's postings and a rank about a twentieth.
func filledPostingsStatistics(ctx context.Context, side *store.SQLiteSideFile) ([]searchStatistic, error) {
	var postings, grams, titles, spellings, signatures int64
	for query, count := range map[string]*int64{
		`SELECT COALESCE(MAX(rowid),0) FROM postings`:                     &postings,
		`SELECT COALESCE(MAX(rowid),0) FROM frequency`:                    &grams,
		`SELECT COUNT(DISTINCT key) FROM live.catalog_search_lexemes`:     &titles,
		`SELECT COALESCE(MAX(rowid),0) FROM spellings`:                    &spellings,
		`SELECT COUNT(*) FROM (SELECT DISTINCT signature FROM spellings)`: &signatures,
	} {
		if err := side.QueryRow(ctx, query).Scan(count); err != nil {
			return nil, err
		}
	}
	if postings == 0 {
		return nil, nil
	}
	per := func(rows, groups int64) int64 { return int64(math.Ceil(float64(rows) / float64(max(groups, 1)))) }
	gram := per(postings, grams)
	return []searchStatistic{
		{"catalog_search_postings", "sqlite_autoindex_catalog_search_postings_1", fmt.Sprintf("%d %d %d %d 1", postings, gram, max(1, gram/2), max(1, gram/20))},
		{"catalog_search_postings", fillEntry, fmt.Sprintf("%d %d 1", postings, per(postings, titles))},
		{"catalog_search_frequency", "sqlite_autoindex_catalog_search_frequency_1", fmt.Sprintf("%d 1", grams)},
		{"catalog_search_spellings", "sqlite_autoindex_catalog_search_spellings_1", fmt.Sprintf("%d %d 1", spellings, per(spellings, signatures))},
	}, nil
}

func installSearchStatistics(ctx context.Context, tx *sql.Tx, stats []searchStatistic) error {
	var has bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='sqlite_stat1')`).Scan(&has); err != nil || !has {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_stat1 WHERE tbl IN ('catalog_search_postings','catalog_search_frequency','catalog_search_spellings',?,?,?)`,
		fillPostings, fillFrequency, fillSpellings); err != nil {
		return err
	}
	for _, s := range stats {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_stat1(tbl,idx,stat) VALUES(?,?,?)`, s.table, s.index, s.stat); err != nil {
			return err
		}
	}
	return nil
}
