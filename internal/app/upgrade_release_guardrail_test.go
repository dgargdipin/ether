package app

import (
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// The upgrade guardrail, from the releases users run.
//
// TestUpgradeWorkBeforeListeningIsConstant starts from beta 7. A server
// still on v0.4.1 or v0.4.0 upgrades through every migration since, and the
// owner's production copy (v0.4.1, 686,804 titles) answered 503 for 112
// seconds while migrations that beta 7 had already applied ran before the
// server listened. These tests start from the database each release's own
// code created (testdata/release-sqlite, written by generate.sh from the
// release's tag), fill every table it has at one size and at ten times that
// size, open it as a server does and require every step before listening —
// each migration, its statistics, and the rest of the open — to do the same
// work at both sizes: the same statements, the same number of runs, and
// pages that do not follow the size of the library.

// guardReleases are the releases users upgrade from.
var guardReleases = []string{"v0.4.1", "v0.4.0"}

// releaseListenDebt names, per release, the steps known to still do work
// before the server listens that follows the library's size. The guard
// fails on any other step, and on a listed step that no longer grows, so
// the list only shrinks.
var releaseListenDebt = map[string][]string{
	// Found when each statement came to be counted on its own: until then a
	// migration's schema pages hid its backfill's growth in the step's sum.
	"v0.4.1": {},
	"v0.4.0": {
		// Rank rebuilds whose triggers and readers need their own online design.
		"pluginitems/58", "state_history_projection/1", "pluginitems/71", "pluginitems/55",
		// Owner-authored On Air looks and configured feeds, not library rows.
		"onair/7", "onair/8",
		// Found when each statement came to be counted on its own.
		"arr_download/3", "arr_download/4", "arr_sync/4", "auth/11", "availability/10", "catalog/93", "catalog_bulk/3", "flows/5", "livetv/37",
		"livetv_dvr/9", "localmedia/15", "plex/3", "plexwatch_pms/9",
		"pluginitems/61", "pluginitems/69", "stats/27",
		"watchlist/18",
	},
}

// guardConfigTables hold what an owner configures, not what a library
// holds; a library ten times the size has as many of them, so the guard
// seeds them at a fixed size. The label is enforced, not assumed: a
// statement before listening that names one of them beside a table the
// guard seeds at the library's size fails (guardConfigJoins), so no later
// migration hides growth behind it.
var guardConfigTables = map[string]string{
	"libraries":                "the owner's libraries",
	"local_roots":              "the folders the owner added to libraries",
	"arr_download_connections": "the configured download clients",
	"sessions_play_caps":       "one declaration per viewer and device",
}

var (
	guardIdentifier   = regexp.MustCompile(`[A-Za-z_][A-Za-z_0-9]*`)
	guardRowStatement = regexp.MustCompile(`(?is)^\s*(INSERT|UPDATE|DELETE|SELECT|WITH|REPLACE)\b`)
)

// guardScaledTables lists the tables of the release's schema that the guard
// seeds at the library's size: every table but the configuration ones.
func guardScaledTables(t *testing.T, release string) map[string]bool {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(releaseDatabase(t, release), "ether.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	scaled := map[string]bool{}
	for _, table := range guardStrings(t, db, `SELECT name FROM sqlite_schema WHERE type='table'
		AND name NOT LIKE 'sqlite\_%' ESCAPE '\' AND name NOT IN ('schema_migrations','schema_migration_progress')`) {
		if _, config := guardConfigTables[table]; !config {
			scaled[strings.ToLower(table)] = true
		}
	}
	return scaled
}

// guardConfigJoins says how statement, when it reads or writes rows, names
// a configuration table beside one the guard seeds at the library's size,
// or "" when it does not.
func guardConfigJoins(statement string, scaled map[string]bool) string {
	if !guardRowStatement.MatchString(statement) {
		return ""
	}
	var config, library []string
	seen := map[string]bool{}
	for _, name := range guardIdentifier.FindAllString(statement, -1) {
		name = strings.ToLower(name)
		if seen[name] {
			continue
		}
		seen[name] = true
		if _, ok := guardConfigTables[name]; ok {
			config = append(config, name)
		} else if scaled[name] {
			library = append(library, name)
		}
	}
	if len(config) == 0 || len(library) == 0 {
		return ""
	}
	sort.Strings(library)
	return strings.Join(config, ", ") + " with " + strings.Join(library, ", ")
}

// guardRows is how many rows the seed writes into table at scale.
func guardRows(table string, scale int) int {
	if _, ok := guardConfigTables[table]; ok {
		return guardTableRows
	}
	if guardLibraryTables.MatchString(table) {
		return guardLibraryRows * scale
	}
	return guardTableRows * scale
}

// Rows one unit of library gives a table. A library table gets more: what
// a chunk of a backfill reads at once is smaller than it at every size.
const (
	guardTableRows   = 300
	guardLibraryRows = 1500
)

// guardLibraryTables grow with the library and hold most of its rows on a
// real server.
var guardLibraryTables = regexp.MustCompile(`^(catalog_titles|catalog_credits|catalog_people|catalog_genres|catalog_keywords|catalog_studios|catalog_countries|catalog_collections?|catalog_networks?|vault_releases|vault_aliases|vault_members|vault_files|resolver_history|availability_.*|network_index_.*|plugin_items|plugin_item_fields|state_.*|debrid_.*|emby_.*|plex_.*)$`)

func TestUpgradeFromReleaseWorkBeforeListeningIsConstant(t *testing.T) {
	for _, release := range guardReleases {
		t.Run(release, func(t *testing.T) {
			t.Parallel()
			small := releaseWorkBeforeListening(t, release, 1)
			large := releaseWorkBeforeListening(t, release, 10)
			grown := stepWorkGrowth(small, large)
			scaled := guardScaledTables(t, release)
			for _, step := range sortedKeys(large) {
				for _, statement := range sortedKeys(large[step]) {
					if joined := guardConfigJoins(statement, scaled); joined != "" {
						t.Errorf("%s names a configuration table beside the library before listening (%s); "+
							"its work follows the library, not the configuration:\n\t%s", step, joined, statement)
					}
				}
			}
			var smallPages, largePages int64
			for _, statements := range small {
				smallPages += totalPages(statements)
			}
			for _, statements := range large {
				largePages += totalPages(statements)
			}
			t.Logf("before listening: %d pages in %d steps on the small library, %d pages in %d steps on one ten times its size",
				smallPages, len(small), largePages, len(large))
			debt := map[string]bool{}
			for _, step := range releaseListenDebt[release] {
				debt[step] = true
			}
			var unexpected []string
			for _, step := range grown {
				name, _, _ := strings.Cut(step, ":")
				if debt[name] {
					t.Logf("known debt from %s: %s", release, step)
					delete(debt, name)
					continue
				}
				unexpected = append(unexpected, step)
			}
			for name := range debt {
				t.Errorf("%s no longer grows before listening from %s; remove it from releaseListenDebt", name, release)
			}
			grown = unexpected
			if len(grown) != 0 {
				t.Fatalf("upgrading a %s database did more work before the server listens on a larger library. Before the server listens an "+
					"upgrade may change the schema and nothing else; move this work to chunks that run afterwards (store/online_upgrade.go):\n%s",
					release, strings.Join(grown, "\n"))
			}
		})
	}
}

// releaseWorkBeforeListening upgrades the release's database, holding scale
// units of library, as a server does, and returns what each step of the
// open cost, statement by statement.
func releaseWorkBeforeListening(t *testing.T, release string, scale int) map[string]map[string]store.SQLiteStatementWork {
	t.Helper()
	dir := releaseLibrary(t, release, scale)
	path := filepath.Join(dir, "ether.db")
	stop := store.AccountSQLiteWork(path)
	defer stop()
	db := openAsServer(t, dir)
	defer db.Close()
	steps := store.SQLiteStepWork(path)
	if len(steps) == 0 {
		t.Fatalf("size %d: no work was counted while the database opened", scale)
	}
	shaped := make(map[string]map[string]store.SQLiteStatementWork, len(steps))
	for step, statements := range steps {
		shaped[step] = statementShapes(statements)
	}
	if err := store.FinishUpgradeSnapshot(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return shaped
}

// stepWorkGrowth lists the steps whose work followed the size of the
// library, the largest growth first, each with the statements that grew.
func stepWorkGrowth(small, large map[string]map[string]store.SQLiteStatementWork) []string {
	type grownStep struct {
		name         string
		small, large store.SQLiteStatementWork
		statements   []string
	}
	sum := func(statements map[string]store.SQLiteStatementWork) store.SQLiteStatementWork {
		var total store.SQLiteStatementWork
		for _, cost := range statements {
			total.Runs += cost.Runs
			total.Pages += cost.Pages
		}
		return total
	}
	var grown []grownStep
	for name, statements := range large {
		before := small[name]
		g := grownStep{name: name, small: sum(before), large: sum(statements)}
		// Each statement is held to the rule on its own as well: a
		// migration's tables and triggers read a thousand schema pages at
		// any size, which would hide a backfill's growth in the step's sum.
		// (store.AccountSQLiteWork has a migration run its statements one by
		// one, so each is counted apart.)
		g.statements = upgradeWorkGrowth(before, statements)
		if !workFollowsSize(g.small, g.large) && len(g.statements) == 0 {
			continue
		}
		if len(g.statements) > 4 {
			g.statements = append(g.statements[:4], fmt.Sprintf("... and %d more", len(g.statements)-4))
		}
		grown = append(grown, g)
	}
	sort.Slice(grown, func(i, j int) bool {
		a, b := grown[i].large.Pages-grown[i].small.Pages, grown[j].large.Pages-grown[j].small.Pages
		if a != b {
			return a > b
		}
		return grown[i].name < grown[j].name
	})
	out := make([]string, 0, len(grown))
	for _, g := range grown {
		out = append(out, fmt.Sprintf("%s: pages %d -> %d, runs %d -> %d\n\t%s", g.name, g.small.Pages, g.large.Pages,
			g.small.Runs, g.large.Runs, strings.Join(g.statements, "\n\t")))
	}
	return out
}

// releaseLibrary creates the database the release's own code created, with
// scale units of library in every table, and returns a data directory with
// nothing else in it.
func releaseLibrary(t *testing.T, release string, scale int) string {
	t.Helper()
	built := releaseDatabase(t, release)
	path := filepath.Join(built, "ether.db")
	seedEveryTable(t, path, scale)
	if keep := os.Getenv("ETHER_GUARD_KEEP"); keep != "" {
		// For a look at the fixture: ETHER_GUARD_KEEP=<dir>.
		image, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(keep, fmt.Sprintf("%s-%dx.db", release, scale)), image, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The release image was unpacked into its own directory. The seed has
	// checkpointed and closed it, so this caller can upgrade it in place.
	return built
}

// releaseDatabase writes the release's new database into a directory of its
// own.
func releaseDatabase(t *testing.T, release string) string {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "release-sqlite", release+".db.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	unzip, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	image, err := os.OpenFile(filepath.Join(dir, "ether.db"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(image, unzip)
	if closeErr := image.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// guardColumn is a column the seed writes.
type guardColumn struct {
	name     string
	affinity byte // 'i' integer, 'r' real, 't' text, 'b' blob
	key      bool // in the primary key or a unique index
	fallback bool // has a default the seed can leave to the table
}

// seedEveryTable writes rows into every table of the database at path:
// rowsFor(table) times scale of them, the same first rows at every scale.
// Values are a function of the row's number, so tables join on it: the
// fifth row of every table names 5 in each of its numbers and keys. A
// column with a default keeps it, unless it is part of a key. The triggers
// of the release run, as they do when a server writes. Planner statistics
// are taken at the end, as a server keeps them.
func seedEveryTable(t *testing.T, path string, scale int) {
	t.Helper()
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(0)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tables := guardStrings(t, db, `SELECT name FROM sqlite_schema WHERE type='table' AND sql NOT LIKE 'CREATE VIRTUAL%'
		AND name NOT LIKE 'sqlite\_%' ESCAPE '\' AND name NOT IN ('schema_migrations','schema_migration_progress') ORDER BY name`)
	virtual := guardStrings(t, db, `SELECT name FROM sqlite_schema WHERE type='table' AND sql LIKE 'CREATE VIRTUAL%'`)
	shadow := func(table string) bool {
		for _, v := range virtual {
			if strings.HasPrefix(table, v+"_") {
				return true
			}
		}
		return false
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var empty []string
	for _, table := range tables {
		if shadow(table) {
			continue
		}
		columns := guardColumns(t, tx, table)
		if len(columns) == 0 {
			continue
		}
		if written, err := guardSeedTable(t, tx, table, columns, guardRows(table, scale)); written == 0 {
			empty = append(empty, fmt.Sprintf("%s (%v)", table, err))
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if scale == 1 && testing.Verbose() && len(empty) != 0 {
		t.Logf("the seed could not write %d tables: %s", len(empty), strings.Join(empty, "; "))
	}
	if _, err := db.ExecContext(ctx, `PRAGMA analysis_limit=0; ANALYZE; PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		t.Fatalf("analyse: %v", err)
	}
}

func guardColumns(t *testing.T, tx *sql.Tx, table string) []guardColumn {
	t.Helper()
	rows, err := tx.Query(`SELECT name, UPPER(type), "notnull", dflt_value IS NOT NULL, pk, hidden FROM pragma_table_xinfo(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	var columns []guardColumn
	for rows.Next() {
		var name, kind string
		var notNull, hasDefault bool
		var pk, hidden int
		if err := rows.Scan(&name, &kind, &notNull, &hasDefault, &pk, &hidden); err != nil {
			t.Fatal(err)
		}
		if hidden != 0 {
			continue // generated
		}
		c := guardColumn{name: name, key: pk > 0, fallback: hasDefault}
		switch {
		case strings.Contains(kind, "INT"), strings.Contains(kind, "BOOL"):
			c.affinity = 'i'
		case strings.Contains(kind, "CHAR"), strings.Contains(kind, "TEXT"), strings.Contains(kind, "CLOB"):
			c.affinity = 't'
		case strings.Contains(kind, "BLOB"):
			c.affinity = 'b'
		case strings.Contains(kind, "REAL"), strings.Contains(kind, "FLOA"), strings.Contains(kind, "DOUB"):
			c.affinity = 'r'
		case kind == "":
			c.affinity = 't'
		default:
			c.affinity = 'i'
		}
		columns = append(columns, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	unique := guardStrings(t, tx, `SELECT DISTINCT c.name FROM pragma_index_list(?) i, pragma_index_info(i.name) c WHERE i."unique"=1 AND c.name IS NOT NULL`, table)
	for i := range columns {
		if slices.Contains(unique, columns[i].name) {
			columns[i].key = true
		}
	}
	return columns
}

// guardJSONColumn names a text column that holds a document.
var guardJSONColumn = regexp.MustCompile(`(?i)(json|^data$|fields|payload|spec|^meta|attrs|settings|^config|^raw|^extra|^body|_doc$|document|^info$|details|snapshot|^rules$|^tabs$|hints|^files$)`)

// guardRatingKey is the rating key of row i: a movie, a show, a season and
// an episode in turn, so every table that names titles names the same ones
// in the same rows, and a key's kind is what the catalogue would hold.
const guardRatingKey = `(CASE i%4 WHEN 0 THEN 1000000000000000+i WHEN 1 THEN 2000000000000000+i
	WHEN 2 THEN 3000000000000000+i*10000+1 ELSE 4000000000000000+i*10000000+10001 END)`

// guardKeyColumn names an integer column that holds a rating key.
var guardKeyColumn = regexp.MustCompile(`^(key|rating_key|item_key|title_key|parent_key|canonical_key|catalog_key|library_catalog_key|member_key)$`)

// guardOverrides are values a migration reads that the generic seed would
// not give it: the kinds of titles and releases, the evidence a backfill
// joins on.
var guardOverrides = map[string]map[string]string{
	"catalog_titles": {
		"type":     `(CASE i%4 WHEN 0 THEN 'movie' WHEN 1 THEN 'show' WHEN 2 THEN 'season' ELSE 'episode' END)`,
		"show_key": `(CASE WHEN i%4=0 THEN 0 ELSE 2000000000000000+i END)`,
		"adult":    "0",
	},
	"vault_releases": {
		"kind": `(CASE i%2 WHEN 0 THEN 'usenet' ELSE 'torrent' END)`,
	},
	"resolver_history": {
		"release_id": "printf('k%07d',i)",
	},
	"state_history": {"completed": "1"},
	"state_watch":   {"view_count": "1"},
	// A play an hour, so the history spans more days the larger the
	// library, and a rollup by day writes more rows as it grows. Most plays
	// are History (no attempt time); every tenth is a refused attempt.
	"stats_plays": {
		"started":    "i*3600",
		"attempt_ms": "(CASE WHEN i%10=0 THEN i END)",
		"id":         "(CASE WHEN i%10=0 THEN printf('refusal-%07d',i) ELSE printf('k%07d',i) END)",
	},
}

// guardSeedTable writes rows rows into table and reports how many it kept.
// A row the table refuses (a check) is left out; when a trigger refuses the
// statement, it is tried again with plainer values, then left out.
func guardSeedTable(t *testing.T, tx *sql.Tx, table string, columns []guardColumn, rows int) (int, error) {
	t.Helper()
	ctx := context.Background()
	var failed error
	for _, plain := range []bool{false, true} {
		var names, values []string
		for _, c := range columns {
			override, overridden := guardOverrides[table][c.name]
			if c.fallback && !c.key && !overridden {
				continue
			}
			names = append(names, `"`+c.name+`"`)
			switch {
			case overridden:
				values = append(values, override)
			case c.affinity == 'i' && guardKeyColumn.MatchString(c.name):
				values = append(values, guardRatingKey)
			default:
				values = append(values, guardSeedValue(c, plain))
			}
		}
		query := `INSERT OR IGNORE INTO "` + table + `"(` + strings.Join(names, ",") + `)
			WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) SELECT ` + strings.Join(values, ",") + ` FROM n`
		if len(names) == 0 {
			// Every column has a default: one row of defaults.
			query = `INSERT OR IGNORE INTO "` + table + `" DEFAULT VALUES`
		}
		if _, err := tx.ExecContext(ctx, `SAVEPOINT seed`); err != nil {
			t.Fatal(err)
		}
		var written int64
		result, err := tx.ExecContext(ctx, query, rows)
		if err == nil {
			written, err = result.RowsAffected()
		}
		if err == nil && written > 0 {
			if _, err := tx.ExecContext(ctx, `RELEASE seed`); err != nil {
				t.Fatal(err)
			}
			return int(written), nil
		}
		failed = err
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO seed; RELEASE seed`); err != nil {
			t.Fatal(err)
		}
	}
	return 0, failed
}

// guardSeedValue is the SQL for column c's value in row i. Plain values are
// what a check most often allows: small numbers and empty text.
func guardSeedValue(c guardColumn, plain bool) string {
	switch c.affinity {
	case 'i':
		if plain && !c.key {
			return "i%2"
		}
		return "i"
	case 'r':
		return "i*1.0"
	case 'b':
		return "CAST(printf('b%07d',i) AS BLOB)"
	}
	if !c.key && guardJSONColumn.MatchString(c.name) {
		return "'{}'"
	}
	if plain && !c.key {
		return "''"
	}
	return "printf('k%07d',i)"
}

type guardQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func guardStrings(t *testing.T, db guardQuerier, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGuardFixtureKeep(t *testing.T) {
	if os.Getenv("ETHER_GUARD_KEEP") == "" {
		t.Skip("ETHER_GUARD_KEEP is not set")
	}
	releaseLibrary(t, "v0.4.1", 1)
	releaseLibrary(t, "v0.4.1", 10)
}

// TestReleaseBackfillChunks finishes the upgrade of a v0.4.1 database ten
// times the guard's size and reports, per step that ran after the server
// listened, its chunks, the most rows one chunk took and its longest hold.
// Holds depend on the machine, so they are reported, never asserted.
func TestReleaseBackfillChunks(t *testing.T) {
	if os.Getenv("ETHER_RELEASE_HOLDS") == "" {
		t.Skip("ETHER_RELEASE_HOLDS is not set")
	}
	ctx := context.Background()
	db := openAsServer(t, releaseLibrary(t, "v0.4.1", 10))
	defer db.Close()
	if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatalf("finish the upgrade: %v", err)
	}
	backfills := store.OnlineBackfills(ctx, db)
	sort.Slice(backfills, func(i, j int) bool { return backfills[i].MaxHold > backfills[j].MaxHold })
	for _, b := range backfills {
		if !b.Finished {
			t.Errorf("%s did not finish", b.Migration)
		}
		t.Logf("| %s | %d | %d | %s |", b.Migration, b.Chunks, b.MaxRows, b.MaxHold.Round(time.Millisecond))
	}
	// The indexes built on large tables, by table swap (#1744): turns that
	// copied or retired rows, the most rows one moved against its pace, and
	// the longest hold.
	for _, s := range store.OnlineTableSwaps(ctx, db) {
		if s.Over != 0 {
			t.Errorf("%d turns of the %s swap moved more rows than their pace allowed", s.Over, s.Table)
		}
		t.Logf("| swap %s | %d | %d of %d | %s | restarts %d |", s.Table, s.Turns, s.MaxRows, s.MaxLimit, s.MaxHold.Round(time.Millisecond), s.Restarts)
	}
	builds := store.OnlineIndexBuilds(ctx, db)
	t.Logf("index builds: %d built, %d interrupted, %d promoted past waiting writers", builds.Built, builds.Interrupted, builds.Promoted)
	// The tables an online upgrade indexes in place, by an idle writer
	// promoted after 20 passes, and what an index there would hold: the
	// widest index the table has, built again in a transaction that is
	// rolled back.
	refusals, err := store.TableSwapRefusals(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range refusals {
		held, index := inPlaceIndexHold(t, db, r.Table)
		t.Logf("| in place %s | %d rows | %s | %s held %s |", r.Table, r.Rows, r.Reason, index, held.Round(time.Millisecond))
	}
}

// inPlaceIndexHold times the probe in a transaction that it rolls back.
func inPlaceIndexHold(t *testing.T, db *sql.DB, table string) (time.Duration, string) {
	t.Helper()
	ctx := context.Background()
	name, statement := inPlaceIndexProbe(t, db, table)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	_, err = conn.ExecContext(ctx, statement)
	held := time.Since(began)
	if _, rerr := conn.ExecContext(ctx, `ROLLBACK`); rerr != nil {
		t.Fatal(rerr)
	}
	if err != nil {
		t.Fatalf("index %s again: %v", table, err)
	}
	return held, name
}

// SQLite stores explicit index definitions without IF NOT EXISTS. Replace
// just the index name, preserving expressions, collations and predicates.
var guardIndexHead = regexp.MustCompile(`(?is)^(CREATE\s+(?:UNIQUE\s+)?INDEX\s+)(?:"(?:[^"]|"")*"|'(?:[^']|'')*'|\[[^]]+\]|` + "`[^`]*`" + `|\S+)\s+ON\s+`)

func inPlaceIndexProbe(t *testing.T, db *sql.DB, table string) (name, statement string) {
	t.Helper()
	const probe = "guard_in_place_probe"
	ctx := t.Context()
	var ddl sql.NullString
	err := db.QueryRowContext(ctx, `SELECT il.name, s.sql FROM pragma_index_list(?) il
		LEFT JOIN sqlite_schema s ON s.type='index' AND s.name=il.name
		ORDER BY (SELECT COUNT(*) FROM pragma_index_xinfo(il.name) ii WHERE ii.key=1) DESC, il.name LIMIT 1`, table).Scan(&name, &ddl)
	var columns string
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// SQLite cannot index the implicit rowid. Prefer a declared
		// INTEGER PRIMARY KEY alias, otherwise a real stored column.
		var column string
		if err := db.QueryRowContext(ctx, `SELECT name FROM pragma_table_xinfo(?) WHERE hidden=0 ORDER BY pk>0 DESC,cid LIMIT 1`, table).Scan(&column); err != nil {
			t.Fatalf("probe column for %s: %v", table, err)
		}
		name, columns = "column "+column, quoteUpgradeName(column)
	case err != nil:
		t.Fatal(err)
	case ddl.Valid:
		if !guardIndexHead.MatchString(ddl.String) {
			t.Fatalf("unrecognized index definition: %s", ddl.String)
		}
		return name, guardIndexHead.ReplaceAllString(ddl.String, "${1}"+probe+" ON ")
	default:
		// PRIMARY KEY and UNIQUE constraints have no stored CREATE INDEX.
		if err := db.QueryRowContext(ctx, `SELECT group_concat(term, ',') FROM (
			SELECT printf('"%w" COLLATE "%w" %s', name, coll, CASE WHEN "desc" THEN 'DESC' ELSE 'ASC' END) AS term
			FROM pragma_index_xinfo(?) WHERE key=1 ORDER BY seqno)`, name).Scan(&columns); err != nil {
			t.Fatalf("probe keys for %s: %v", name, err)
		}
		return name, "CREATE UNIQUE INDEX " + probe + " ON " + quoteUpgradeName(table) + "(" + columns + ")"
	}
	return name, "CREATE INDEX " + probe + " ON " + quoteUpgradeName(table) + "(" + columns + ")"
}

func TestInPlaceIndexHoldRebuildsStoredKeys(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	const expr = ` ON channels(lower(name),length(name) DESC) WHERE enabled=1`
	if _, err := db.Exec(`CREATE TABLE channels(id TEXT PRIMARY KEY, name TEXT, enabled INTEGER);
		INSERT INTO channels VALUES ('a','Foo',1),('b','foo',0);
		CREATE UNIQUE INDEX "channel names"` + expr + `;
		CREATE TABLE pairs("first key" TEXT COLLATE NOCASE, second INTEGER, UNIQUE("first key",second DESC));
		CREATE TABLE plain(id INTEGER PRIMARY KEY, data TEXT);`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ table, want string }{
		{"channels", "CREATE UNIQUE INDEX guard_in_place_probe" + expr},
		{"pairs", `CREATE UNIQUE INDEX guard_in_place_probe ON "pairs"("first key" COLLATE "NOCASE" ASC,"second" COLLATE "BINARY" DESC)`},
		{"plain", `CREATE INDEX guard_in_place_probe ON "plain"("id")`},
	} {
		if _, got := inPlaceIndexProbe(t, db, tc.table); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.table, got, tc.want)
		}
		inPlaceIndexHold(t, db, tc.table)
		if sqliteIndexExists(t, db, "guard_in_place_probe") {
			t.Fatal("probe survived rollback")
		}
	}
}
