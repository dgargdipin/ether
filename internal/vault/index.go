package vault

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

var vaultListCommonIndexes = []string{
	`CREATE INDEX vault_list_last_used ON vault_releases(last_used DESC, key DESC) WHERE dead=0`,
	`CREATE INDEX vault_list_added ON vault_releases(added DESC, key DESC) WHERE dead=0`,
	`CREATE INDEX vault_list_size ON vault_releases(size DESC, key DESC) WHERE dead=0`,
	`CREATE INDEX vault_list_uses ON vault_releases(uses DESC, key DESC) WHERE dead=0`,
	`CREATE INDEX vault_list_kind ON vault_releases(kind, key) WHERE dead=0`,
	`CREATE INDEX vault_list_health ON vault_releases(health, key) WHERE dead=0`,
	`CREATE INDEX vault_list_source ON vault_releases(source, key) WHERE dead=0`,
	`CREATE INDEX vault_list_kind_last_used ON vault_releases(kind, last_used DESC, key DESC) WHERE dead=0`,
	`CREATE INDEX vault_list_health_last_used ON vault_releases(health, last_used DESC, key DESC) WHERE dead=0`,
	`CREATE INDEX vault_list_kind_health_last_used ON vault_releases(kind, health, last_used DESC, key DESC) WHERE dead=0`,
}

const nameSortBackfill = "vault_name_sort_backfill"

// nameSortRows is the most releases one name_sort chunk covers.
const nameSortRows = 1000

func vaultListIndexes(name string) string {
	var sql strings.Builder
	for _, ddl := range vaultListCommonIndexes {
		sql.WriteString(strings.Replace(ddl, "CREATE INDEX ", "CREATE INDEX IF NOT EXISTS ", 1) + ";\n")
	}
	sql.WriteString("CREATE INDEX IF NOT EXISTS vault_list_name ON vault_releases(" + name + ", key) WHERE dead=0;\n")
	return sql.String()
}

// nameSortChunk fills name_sort for the next range of releases. A name
// filled here reaches the full-text index through its update trigger.
func nameSortChunk(d store.Dialect) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		r, err := store.NextKeyRange(ctx, tx, "vault_releases", "", "key", cursor, nameSortRows)
		if err != nil {
			return "", false, err
		}
		if d == store.Postgres {
			// Pure 7-bit ASCII names fold identically via translate and
			// namematch.Fold; namematch_fold is the SQL twin of the rest.
			_, err := tx.ExecContext(ctx, `UPDATE vault_releases SET name_sort = CASE
			WHEN octet_length(name) = length(name) THEN translate(name, 'ABCDEFGHIJKLMNOPQRSTUVWXYZ', 'abcdefghijklmnopqrstuvwxyz')
			ELSE namematch_fold(name) END
			WHERE `+r.Where+` AND name <> '' AND name_sort = ''`, r.Args...)
			return r.Next, r.Last, err
		}
		// Pure 7-bit ASCII rows fold identically in SQLite's lower() and
		// namematch.Fold; the rest fold in Go with the write path's helper.
		if _, err := tx.ExecContext(ctx, `UPDATE vault_releases SET name_sort=lower(name) WHERE `+r.Where+
			` AND name<>'' AND name_sort='' AND name NOT GLOB '`+store.SQLiteNonASCIIGlob+`'`, r.Args...); err != nil {
			return "", false, err
		}
		rows, err := tx.QueryContext(ctx, `SELECT key,name FROM vault_releases WHERE `+r.Where+
			` AND name_sort='' AND name GLOB '`+store.SQLiteNonASCIIGlob+`'`, r.Args...)
		if err != nil {
			return "", false, err
		}
		folded := map[string]string{}
		for rows.Next() {
			var key, name string
			if err := rows.Scan(&key, &name); err != nil {
				rows.Close()
				return "", false, err
			}
			folded[key] = foldNameSort(name)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return "", false, err
		}
		for key, name := range folded {
			if _, err := tx.ExecContext(ctx, `UPDATE vault_releases SET name_sort=? WHERE key=?`, name, key); err != nil {
				return "", false, err
			}
		}
		// A name filled above reached the full-text index through its
		// update trigger; index the range's other rows (empty names) here.
		// The triggers only remove a row the index holds.
		if _, err := tx.ExecContext(ctx, `INSERT INTO vault_releases_fts(rowid, name_sort)
 SELECT rowid,name_sort FROM vault_releases WHERE `+r.Where+`
 AND NOT EXISTS (SELECT 1 FROM vault_releases_fts_docsize d WHERE d.id=vault_releases.rowid)`, r.Args...); err != nil {
			return "", false, err
		}
		return r.Next, r.Last, nil
	}
}

// unfilledNameSearchPlan matches folded against the folded names while
// name_sort and its full-text index are filled after an upgrade.
func (v *library) unfilledNameSearchPlan(ctx context.Context, folded string) searchPlan {
	name := v.nameSortSQL(ctx, "name_sort")
	if store.DialectOf(v.DB) == store.Postgres {
		return searchPlan{fromSQL: "vault_releases", whereParts: []string{"strpos(" + name + ", ?) > 0"}, args: []any{folded}}
	}
	return searchPlan{fromSQL: "vault_releases", whereParts: []string{name + ` LIKE ? ESCAPE '\'`}, args: []any{"%" + escapeLike(folded) + "%"}}
}

// nameSortSQL is what readers read for a release's folded name: name_sort,
// or until it is filled after an upgrade, the name folded in SQL. SQLite's
// lower() folds ASCII as name_sort does and case only for the rest.
func (v *library) nameSortSQL(ctx context.Context, column string) string {
	if v.libraryReady(ctx, nameSortBackfill) {
		return column
	}
	name := strings.TrimSuffix(column, "name_sort") + "name"
	fold := "lower(" + name + ")"
	if store.DialectOf(v.DB) == store.Postgres {
		fold = "namematch_fold(" + name + ")"
	}
	return "(CASE WHEN " + column + "<>'' THEN " + column + " ELSE " + fold + " END)"
}

func backfillVaultNameSortSQLite(ctx context.Context, tx *sql.Tx, batchSize int) error {
	// Pure 7-bit ASCII rows fold identically in SQLite C lower() and namematch.Fold.
	if _, err := tx.ExecContext(ctx, `UPDATE vault_releases SET name_sort = lower(name) WHERE name NOT GLOB '`+store.SQLiteNonASCIIGlob+`'`); err != nil {
		return err
	}
	// Fold non-ASCII rows in Go batches using the exact same helper as the write path.
	type item struct {
		key  string
		name string
	}
	stmt, err := tx.PrepareContext(ctx, `UPDATE vault_releases SET name_sort=? WHERE key=?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	first := true
	var lastKey string
	for {
		var rows *sql.Rows
		if first {
			rows, err = tx.QueryContext(ctx,
				`SELECT key, name FROM vault_releases WHERE name GLOB '`+store.SQLiteNonASCIIGlob+`' ORDER BY key LIMIT ?`,
				batchSize,
			)
		} else {
			rows, err = tx.QueryContext(ctx,
				`SELECT key, name FROM vault_releases WHERE key>? AND name GLOB '`+store.SQLiteNonASCIIGlob+`' ORDER BY key LIMIT ?`,
				lastKey, batchSize,
			)
		}
		if err != nil {
			return err
		}
		batch := make([]item, 0, batchSize)
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.key, &it.name); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, it)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, it := range batch {
			if _, err := stmt.ExecContext(ctx, foldNameSort(it.name), it.key); err != nil {
				return err
			}
		}
		first = false
		lastKey = batch[len(batch)-1].key
		if len(batch) < batchSize {
			break
		}
	}
	return nil
}

func init() {
	store.RegisterAfter("vault", "search_unicode")
	store.Register("vault", 1, `
CREATE TABLE vault_releases(key TEXT PRIMARY KEY,kind TEXT NOT NULL,name TEXT NOT NULL,title_key TEXT NOT NULL,tmdb BIGINT NOT NULL,year INTEGER NOT NULL,season INTEGER NOT NULL,episode INTEGER NOT NULL,size BIGINT NOT NULL,segments INTEGER NOT NULL,pack TEXT NOT NULL,off BIGINT NOT NULL,len INTEGER NOT NULL,crc BIGINT NOT NULL,holders TEXT NOT NULL,source TEXT NOT NULL,added BIGINT NOT NULL,last_used BIGINT NOT NULL,uses INTEGER NOT NULL DEFAULT 1,health INTEGER NOT NULL DEFAULT 0,health_at BIGINT NOT NULL DEFAULT 0,dead INTEGER NOT NULL DEFAULT 0,private INTEGER NOT NULL,profile_fp TEXT NOT NULL,avoided BIGINT NOT NULL DEFAULT 0,searches_avoided BIGINT NOT NULL DEFAULT 0,info TEXT NOT NULL);
CREATE TABLE vault_aliases(indexer_id TEXT NOT NULL,release_id TEXT NOT NULL,key TEXT NOT NULL,PRIMARY KEY(indexer_id,release_id));
CREATE TABLE vault_members(key TEXT NOT NULL,member INTEGER NOT NULL,season INTEGER NOT NULL,episode INTEGER NOT NULL,size BIGINT NOT NULL,PRIMARY KEY(key,member));
CREATE TABLE vault_copies(key TEXT NOT NULL,node TEXT NOT NULL,pack TEXT NOT NULL,off BIGINT NOT NULL,len INTEGER NOT NULL,crc BIGINT NOT NULL,PRIMARY KEY(key,node));
CREATE INDEX vault_title ON vault_releases(title_key,season,episode);
CREATE INDEX vault_tmdb ON vault_releases(tmdb);
CREATE INDEX vault_members_ep ON vault_members(season,episode);
`)
	store.Register("vault", 2, `
ALTER TABLE vault_releases ADD COLUMN cache_id TEXT NOT NULL DEFAULT '';
CREATE INDEX vault_cache_id ON vault_releases(cache_id);
CREATE INDEX vault_alias_key ON vault_aliases(key,indexer_id,release_id);
UPDATE vault_releases SET cache_id=COALESCE((SELECT MIN(a.release_id) FROM vault_aliases a WHERE a.key=vault_releases.key AND a.indexer_id=vault_releases.source AND a.indexer_id<>'legacy:nzb'),'') WHERE kind='usenet' AND info NOT LIKE '%"fullSeason":true%';
`)
	store.Register("vault", 3, `
CREATE TABLE vault_tracks(
	key TEXT NOT NULL,
	season INTEGER NOT NULL DEFAULT 0,
	episode INTEGER NOT NULL DEFAULT 0,
	info_json TEXT NOT NULL,
	updated_at BIGINT NOT NULL,
	PRIMARY KEY(key,season,episode)
);
CREATE INDEX vault_tracks_updated ON vault_tracks(updated_at);
`)
	store.Register("vault", 4, `
CREATE INDEX vault_nzb_name_size ON vault_releases(name,size) WHERE kind='usenet';
`)
	store.Register("vault", 5, `
CREATE INDEX vault_speed_sample ON vault_releases(added DESC, key) WHERE kind='usenet' AND dead=0 AND segments>0;
`)
	store.Register("vault", 6, `ALTER TABLE vault_releases ADD COLUMN owner_match INTEGER NOT NULL DEFAULT 0;`)
	store.Register("vault", 7, `
CREATE TABLE vault_member_episodes(key TEXT NOT NULL, member INTEGER NOT NULL, season INTEGER NOT NULL, episode INTEGER NOT NULL, PRIMARY KEY(key,season,episode,member));
`)
	store.Register("vault", 8, `
ALTER TABLE vault_releases ADD COLUMN catalog_key BIGINT NOT NULL DEFAULT 0;
ALTER TABLE vault_releases ADD COLUMN title_type TEXT NOT NULL DEFAULT '';
ALTER TABLE vault_releases ADD COLUMN tvdb BIGINT NOT NULL DEFAULT 0;
ALTER TABLE vault_releases ADD COLUMN imdb TEXT NOT NULL DEFAULT '';
CREATE INDEX vault_catalog_key ON vault_releases(catalog_key);
CREATE INDEX vault_tvdb ON vault_releases(tvdb);
CREATE INDEX vault_imdb ON vault_releases(imdb);
`)
	// name_sort is added before the server listens and filled after it, in
	// chunks (nameSortChunk), once vault/10's full-text triggers index each
	// name as it is filled. Until then readers fold name themselves
	// (nameSortSQL). The list indexes are built after listening too.
	store.Register("vault", 9, `ALTER TABLE vault_releases ADD COLUMN name_sort TEXT NOT NULL DEFAULT '';`+store.BackfillPending(nameSortBackfill))
	store.RegisterDialect("vault", 9, store.Postgres, namematch.PostgresFoldFunction()+";"+
		`ALTER TABLE vault_releases ADD COLUMN name_sort TEXT COLLATE "C" NOT NULL DEFAULT '';`+store.BackfillPending(nameSortBackfill))
	store.Register("vault_list_indexes", 1, vaultListIndexes(`name_sort`))
	store.RegisterDialect("vault_list_indexes", 1, store.Postgres, vaultListIndexes(`name_sort COLLATE "C"`))
	store.RegisterAfterVersion("vault_list_indexes", 1, "vault", 9)
	store.RegisterBackfill(nameSortBackfill, "vault", 10, nameSortChunk(store.SQLite), nameSortChunk(store.Postgres))
	store.Register("vault", 10, `
CREATE VIRTUAL TABLE vault_releases_fts USING fts5(name_sort, content='vault_releases', tokenize='trigram');
CREATE TRIGGER vault_releases_fts_insert AFTER INSERT ON vault_releases BEGIN
 INSERT INTO vault_releases_fts(rowid, name_sort) VALUES (new.rowid, new.name_sort);
END;
CREATE TRIGGER vault_releases_fts_delete AFTER DELETE ON vault_releases
WHEN EXISTS (SELECT 1 FROM vault_releases_fts_docsize WHERE id=old.rowid) BEGIN
 INSERT INTO vault_releases_fts(vault_releases_fts, rowid, name_sort) VALUES ('delete', old.rowid, old.name_sort);
END;
CREATE TRIGGER vault_releases_fts_update AFTER UPDATE OF name_sort ON vault_releases WHEN old.name_sort IS NOT new.name_sort BEGIN
 INSERT INTO vault_releases_fts(vault_releases_fts, rowid, name_sort)
  SELECT 'delete', old.rowid, old.name_sort WHERE EXISTS (SELECT 1 FROM vault_releases_fts_docsize WHERE id=old.rowid);
 INSERT INTO vault_releases_fts(rowid, name_sort) VALUES (new.rowid, new.name_sort);
END;`+vaultSearchGenSchema+`
CREATE TRIGGER vault_releases_search_gen_insert AFTER INSERT ON vault_releases BEGIN
 UPDATE vault_search_gen SET gen=gen+1 WHERE id=1;
END;
CREATE TRIGGER vault_releases_search_gen_delete AFTER DELETE ON vault_releases BEGIN
 UPDATE vault_search_gen SET gen=gen+1 WHERE id=1;
END;
CREATE TRIGGER vault_releases_search_gen_update AFTER UPDATE OF name_sort, dead, kind, health, source ON vault_releases WHEN old.name_sort IS NOT new.name_sort OR old.dead IS NOT new.dead OR old.kind IS NOT new.kind OR old.health IS NOT new.health OR old.source IS NOT new.source BEGIN
 UPDATE vault_search_gen SET gen=gen+1 WHERE id=1;
END;`)
	store.RegisterDialect("vault", 10, store.Postgres,
		store.PostgresEmptyTrigramIndexDDL("vault_releases", vaultNameTrgmIndex, vaultNameTrgmIndexDef)+
			vaultSearchGenSchema+`
CREATE FUNCTION vault_bump_search_gen() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF current_setting('vault.gen_bumped', true) = '1' THEN
  RETURN NULL;
 END IF;
 PERFORM set_config('vault.gen_bumped', '1', true);
 UPDATE vault_search_gen SET gen=gen+1 WHERE id=1;
 RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER vault_releases_search_gen_insert
 AFTER INSERT ON vault_releases
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
 EXECUTE FUNCTION vault_bump_search_gen();
CREATE CONSTRAINT TRIGGER vault_releases_search_gen_delete
 AFTER DELETE ON vault_releases
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
 EXECUTE FUNCTION vault_bump_search_gen();
CREATE CONSTRAINT TRIGGER vault_releases_search_gen_update
 AFTER UPDATE OF name_sort, dead, kind, health, source ON vault_releases
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
 WHEN (OLD.name_sort IS DISTINCT FROM NEW.name_sort OR OLD.dead IS DISTINCT FROM NEW.dead OR OLD.kind IS DISTINCT FROM NEW.kind OR OLD.health IS DISTINCT FROM NEW.health OR OLD.source IS DISTINCT FROM NEW.source)
 EXECUTE FUNCTION vault_bump_search_gen();`,
	)
	store.RegisterLocalTable("vault_search_gen")
	store.RegisterRestore("vault_search_gen", restoreVaultSearchGen, "vault_search_gen")
	// Rejected records (records.go putRejected). Versions 19 and 20
	// belong to the beta line.
	store.Register("vault", 21, `
ALTER TABLE vault_releases ADD COLUMN outcome_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE vault_releases ADD COLUMN outcome_scope TEXT NOT NULL DEFAULT '';
`)
	// When an alias was added: a rejected document keeps its newest aliases.
	store.Register("vault", 22, `ALTER TABLE vault_aliases ADD COLUMN added BIGINT NOT NULL DEFAULT 0;`)
	// Rejected retention reads rejected rows only, oldest first; its
	// statements repeat this predicate (rejectedRowsWhere).
	store.Register("vault", 23, `CREATE INDEX vault_rejected_order ON vault_releases(added, key, dead, len) WHERE `+rejectedRowsWhere+`;`)
	// The deployment's one recheck walk: who holds it, until when, and when
	// its last check began (database clock, milliseconds).
	store.Register("vault", 24, `
CREATE TABLE vault_recheck_lease (id INTEGER PRIMARY KEY, node_id TEXT NOT NULL DEFAULT '', expires_at BIGINT NOT NULL DEFAULT 0, last_check BIGINT NOT NULL DEFAULT 0);
INSERT INTO vault_recheck_lease(id) VALUES (1);
`)
	store.RegisterLocalTable("vault_recheck_lease")
}

const (
	vaultNameTrgmIndex    = "vault_list_name_trgm"
	vaultNameTrgmIndexDef = `USING gin (name_sort %1$s) WHERE dead=0`
	vaultSearchGenSchema  = `
CREATE TABLE vault_search_gen(id INTEGER PRIMARY KEY CHECK (id=1), gen BIGINT NOT NULL DEFAULT 1);
INSERT INTO vault_search_gen(id, gen) VALUES(1, 1) ON CONFLICT(id) DO NOTHING;
`
)

// restoreVaultSearchGen advances the local search generation once after a
// logical restore so no live vault instance retains pre-restore cached key sets.
func restoreVaultSearchGen(ctx context.Context, tx *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
	return func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO vault_search_gen(id,gen) VALUES(1,2)
			ON CONFLICT(id) DO UPDATE SET gen=vault_search_gen.gen+1`)
		return err
	}, nil
}

// RunPostgresSearchIndexes builds vault_list_name_trgm concurrently in the
// background on existing PostgreSQL databases upgraded to migration 10, so
// large vaults never block startup waiting on a synchronous GIN build.
func RunPostgresSearchIndexes(ctx context.Context, db *sql.DB, log *slog.Logger) {
	runPostgresSearchIndexes(ctx, db, log, func(ctx context.Context, _ int, _ error) bool {
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		}
	})
}

func runPostgresSearchIndexes(ctx context.Context, db *sql.DB, log *slog.Logger, onRetry func(ctx context.Context, attempt int, err error) bool) {
	if db == nil || store.DialectOf(db) != store.Postgres {
		return
	}
	for attempt := 1; ctx.Err() == nil; attempt++ {
		ready, err := ensurePostgresSearchIndexes(ctx, db)
		if ready {
			return
		}
		if err != nil && ctx.Err() == nil && log != nil {
			log.Warn("vault: trigram search index", "err", err)
		}
		if onRetry == nil || !onRetry(ctx, attempt, err) {
			return
		}
	}
}

func ensurePostgresSearchIndexes(ctx context.Context, db *sql.DB) (bool, error) {
	valid, err := store.PostgresIndexValid(ctx, db, vaultNameTrgmIndex)
	if err != nil || valid {
		return valid, err
	}
	return store.TryPostgresIndexBuild(ctx, db, func(conn *sql.Conn) error {
		opclass, err := store.PostgresTrigramClass(ctx, conn)
		if err != nil || opclass == "" {
			// Servers without pg_trgm keep the scan path.
			return err
		}
		def := `vault_releases ` + strings.ReplaceAll(vaultNameTrgmIndexDef, "%1$s", opclass)
		return store.BuildPostgresIndex(ctx, conn, vaultNameTrgmIndex, def)
	})
}

func foldNameSort(name string) string {
	return namematch.Fold(name)
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

const (
	sqliteFTSProbeLimit       = 2000
	sourceSearchProbeLimit    = 50000
	searchProbeTTL            = 15 * time.Second
	searchProbeCacheMax       = 256
	sourceSortCacheMaxEntries = 8
	sourceSortCacheMaxRows    = 100000
	pgTrgmNegativeRecheck     = 10 * time.Second
)

type searchProbeEntry struct {
	count    int
	limit    int
	gen      uint64
	dbGen    uint64
	hasDBGen bool
	at       time.Time
}

type sourcedKey struct {
	key   Key
	label string
}

type sourceSortCacheKey struct {
	foldedQ    string
	kind       Kind
	hasHealth  bool
	health     Health
	sourceHash string
}

type sourceSortCacheEntry struct {
	items    []sourcedKey // sorted ASC by (label, key)
	localGen uint64
	dbGen    uint64
	lastUsed time.Time
}

type searchPlan struct {
	fromSQL    string
	whereParts []string
	args       []any
	useFTS     bool // SQLite FTS5 CROSS JOIN active (requires qualifying vault_releases.name_sort)
	singleShot bool // SortSource: fetch match keys once and sort/paginate in memory
}

func (v *library) invalidateSearchProbeCache() {
	v.searchProbeGen.Add(1)
	v.sourceCacheMu.Lock()
	if len(v.sourceCache) > 0 {
		clear(v.sourceCache)
		v.sourceCacheRows = 0
	}
	v.sourceCacheMu.Unlock()
}

// dbSearchGen reads the trigger-maintained database generation for vault_releases
// search/filter/source columns. Returns (0, false) when unavailable so callers
// can skip cross-request caching rather than serving stale results.
func (v *library) dbSearchGen(ctx context.Context) (uint64, bool) {
	if v.DB == nil {
		return 0, false
	}
	var gen int64
	if err := v.DB.QueryRowContext(ctx, `SELECT gen FROM vault_search_gen WHERE id=1`).Scan(&gen); err != nil || gen <= 0 {
		return 0, false
	}
	return uint64(gen), true
}

func (v *library) pgTrgmAvailable(ctx context.Context) (bool, error) {
	if v.pgTrgmReady.Load() {
		return true, nil
	}
	now := time.Now().UnixNano()
	if last := v.pgTrgmCheckedAt.Load(); last != 0 && now-last < int64(pgTrgmNegativeRecheck) {
		return false, nil
	}
	valid, err := store.PostgresIndexValid(ctx, v.DB, vaultNameTrgmIndex)
	if err != nil {
		return false, err
	}
	if valid {
		v.pgTrgmReady.Store(true)
		return true, nil
	}
	v.pgTrgmCheckedAt.Store(now)
	return false, nil
}

// longestLiteralRun returns the longest contiguous substring of s free of SQL
// LIKE wildcards ('%' and '_') along with its rune count.
func longestLiteralRun(s string) (string, int) {
	var best string
	bestRunes := 0
	start := 0
	runes := 0
	for i, r := range s {
		if r == '%' || r == '_' {
			if runes > bestRunes {
				best = s[start:i]
				bestRunes = runes
			}
			start = i + 1
			runes = 0
			continue
		}
		runes++
	}
	if runes > bestRunes {
		best = s[start:]
		bestRunes = runes
	}
	return best, bestRunes
}

func sqliteFTSSearchPlan(folded, probeTerm string) searchPlan {
	if !strings.ContainsAny(folded, `%_`) {
		return searchPlan{
			fromSQL:    "vault_releases_fts f CROSS JOIN vault_releases ON vault_releases.rowid=f.rowid",
			whereParts: []string{"f.name_sort LIKE ?"},
			args:       []any{"%" + folded + "%"},
			useFTS:     true,
		}
	}
	return searchPlan{
		fromSQL:    "vault_releases_fts f CROSS JOIN vault_releases ON vault_releases.rowid=f.rowid",
		whereParts: []string{"f.name_sort LIKE ?", `vault_releases.name_sort LIKE ? ESCAPE '\'`},
		args:       []any{"%" + probeTerm + "%", "%" + escapeLike(folded) + "%"},
		useFTS:     true,
	}
}

// searchTermSelective probes the trigram index with a bounded LIMIT to decide
// whether the match set is small enough (< limit) to drive from SQLite FTS5 or
// to compute once in memory for SortSource on both SQLite and PostgreSQL.
// Decisions are cached per probe term across paginated requests and upgraded
// transparently if a subsequent caller asks for a higher limit.
func (v *library) searchTermSelective(ctx context.Context, probeTerm string, limit int) (bool, error) {
	dbGen, hasDBGen := v.dbSearchGen(ctx)
	return v.searchTermSelectiveWithGen(ctx, probeTerm, limit, dbGen, hasDBGen)
}

func (v *library) searchTermSelectiveWithGen(ctx context.Context, probeTerm string, limit int, dbGen uint64, hasDBGen bool) (bool, error) {
	gen := v.searchProbeGen.Load()
	now := time.Now()
	probeFresh := func(ent searchProbeEntry) bool {
		if ent.gen != gen {
			return false
		}
		if hasDBGen {
			return ent.hasDBGen && ent.dbGen == dbGen
		}
		return !ent.hasDBGen && now.Sub(ent.at) < searchProbeTTL
	}

	v.searchProbeMu.Lock()
	if ent, ok := v.searchProbe[probeTerm]; ok && probeFresh(ent) {
		if ent.count < ent.limit {
			v.searchProbeMu.Unlock()
			return ent.count < limit, nil
		}
		if ent.limit >= limit {
			v.searchProbeMu.Unlock()
			return false, nil
		}
	}
	v.searchProbeMu.Unlock()

	var count int
	var err error
	if store.DialectOf(v.DB) == store.SQLite {
		err = v.DB.QueryRowContext(
			ctx,
			`SELECT count(*) FROM (SELECT 1 FROM vault_releases_fts WHERE name_sort LIKE ? LIMIT `+strconv.Itoa(limit)+`)`,
			"%"+probeTerm+"%",
		).Scan(&count)
	} else {
		err = v.DB.QueryRowContext(
			ctx,
			`SELECT count(*) FROM (SELECT 1 FROM vault_releases WHERE dead=0 AND name_sort LIKE ? LIMIT `+strconv.Itoa(limit)+`) t`,
			"%"+escapeLike(probeTerm)+"%",
		).Scan(&count)
	}
	if err != nil {
		return false, err
	}
	selective := count < limit

	canStore := v.searchProbeGen.Load() == gen
	if canStore && hasDBGen {
		afterGen, ok := v.dbSearchGen(ctx)
		canStore = ok && afterGen == dbGen
	}
	if canStore {
		v.searchProbeMu.Lock()
		if v.searchProbeGen.Load() == gen {
			if v.searchProbe == nil || len(v.searchProbe) >= searchProbeCacheMax {
				v.searchProbe = make(map[string]searchProbeEntry, 16)
			}
			prev, hasPrev := v.searchProbe[probeTerm]
			if !hasPrev || !probeFresh(prev) || limit >= prev.limit {
				v.searchProbe[probeTerm] = searchProbeEntry{
					count:    count,
					limit:    limit,
					gen:      gen,
					dbGen:    dbGen,
					hasDBGen: hasDBGen,
					at:       time.Now(),
				}
			}
		}
		v.searchProbeMu.Unlock()
	}
	return selective, nil
}

// resolveSearchPlan builds the FROM table expression and WHERE predicate(s) for
// an accent- and case-insensitive substring filter q over vault_releases.name_sort
// on sort-index paths (all sorts except SortSource, plus legacy List).
//
// On SQLite, a query whose longest wildcard-free literal run is 3+ runes probes
// vault_releases_fts with sqliteFTSProbeLimit. Selective terms drive from FTS5
// via CROSS JOIN; common or short terms fall back to plain name_sort LIKE so
// sort-index walks return a page without scanning a large FTS posting list.
//
// On PostgreSQL, the pattern is fully escaped (default ESCAPE '\') and pg_trgm
// indexes literal '%' and '_' characters, so any folded query of 3+ runes uses
// plain name_sort LIKE (binding to vault_list_name_trgm when selective). Queries
// shorter than 3 runes use strpos(name_sort, ?) > 0 so PostgreSQL cannot
// full-scan the GIN index (and avoids LIKE's low selectivity underestimate)
// and walks the sort/source B-tree index instead.
func (v *library) resolveSearchPlan(ctx context.Context, q string) (searchPlan, error) {
	if q == "" {
		return searchPlan{fromSQL: "vault_releases"}, nil
	}
	folded := foldNameSort(q)
	if !v.libraryReady(ctx, nameSortBackfill) {
		return v.unfilledNameSearchPlan(ctx, folded), nil
	}
	if store.DialectOf(v.DB) == store.SQLite {
		probeTerm, probeRunes := longestLiteralRun(folded)
		if probeRunes >= 3 {
			selective, err := v.searchTermSelective(ctx, probeTerm, sqliteFTSProbeLimit)
			if err != nil {
				return searchPlan{}, err
			}
			if selective {
				return sqliteFTSSearchPlan(folded, probeTerm), nil
			}
		}
		return searchPlan{
			fromSQL:    "vault_releases",
			whereParts: []string{`name_sort LIKE ? ESCAPE '\'`},
			args:       []any{"%" + escapeLike(folded) + "%"},
		}, nil
	}
	if utf8.RuneCountInString(folded) < 3 {
		return searchPlan{
			fromSQL:    "vault_releases",
			whereParts: []string{"strpos(name_sort, ?) > 0"},
			args:       []any{folded},
		}, nil
	}
	return searchPlan{
		fromSQL:    "vault_releases",
		whereParts: []string{"name_sort LIKE ?"},
		args:       []any{"%" + escapeLike(folded) + "%"},
	}, nil
}

// resolveSourceSearchPlan chooses between a single-shot trigram match fetch
// (cached sorted (key, source) list with binary-search pagination and page-only
// hydration) and a per-source bucket walk on vault_list_source.
//
// SortSource uses a larger probe limit (sourceSearchProbeLimit) than sort-index
// paths so mid-selectivity searches (e.g., 4k–36k matches) fetch once instead of
// walking every source bucket, while very common terms still walk buckets with
// GIN suppressed on PostgreSQL.
func (v *library) resolveSourceSearchPlan(ctx context.Context, q string, probeLimit int) (searchPlan, error) {
	dbGen, hasDBGen := v.dbSearchGen(ctx)
	return v.resolveSourceSearchPlanWithGen(ctx, q, probeLimit, dbGen, hasDBGen)
}

func (v *library) resolveSourceSearchPlanWithGen(ctx context.Context, q string, probeLimit int, dbGen uint64, hasDBGen bool) (searchPlan, error) {
	if q == "" {
		return searchPlan{fromSQL: "vault_releases"}, nil
	}
	folded := foldNameSort(q)
	if !v.libraryReady(ctx, nameSortBackfill) {
		return v.unfilledNameSearchPlan(ctx, folded), nil
	}
	if store.DialectOf(v.DB) == store.SQLite {
		probeTerm, probeRunes := longestLiteralRun(folded)
		if probeRunes >= 3 {
			selective, err := v.searchTermSelectiveWithGen(ctx, probeTerm, probeLimit, dbGen, hasDBGen)
			if err != nil {
				return searchPlan{}, err
			}
			if selective {
				p := sqliteFTSSearchPlan(folded, probeTerm)
				p.singleShot = true
				return p, nil
			}
		}
		return searchPlan{
			fromSQL:    "vault_releases",
			whereParts: []string{`name_sort LIKE ? ESCAPE '\'`},
			args:       []any{"%" + escapeLike(folded) + "%"},
		}, nil
	}
	if utf8.RuneCountInString(folded) < 3 {
		return searchPlan{
			fromSQL:    "vault_releases",
			whereParts: []string{"strpos(name_sort, ?) > 0"},
			args:       []any{folded},
		}, nil
	}
	hasTrgm, err := v.pgTrgmAvailable(ctx)
	if err != nil {
		return searchPlan{}, err
	}
	if hasTrgm {
		// On PostgreSQL, probe with the full escaped folded term so literal
		// '%' and '_' narrow the count directly through pg_trgm.
		selective, err := v.searchTermSelectiveWithGen(ctx, folded, probeLimit, dbGen, hasDBGen)
		if err != nil {
			return searchPlan{}, err
		}
		if selective {
			return searchPlan{
				fromSQL:    "vault_releases",
				whereParts: []string{"name_sort LIKE ?"},
				args:       []any{"%" + escapeLike(folded) + "%"},
				singleShot: true,
			}, nil
		}
	}
	return searchPlan{
		fromSQL:    "vault_releases",
		whereParts: []string{"strpos(name_sort, ?) > 0"},
		args:       []any{folded},
	}, nil
}

const columns = "key,kind,name,title_key,tmdb,year,season,episode,size,segments,source,added,last_used,uses,health,health_at,private,profile_fp,info,cache_id,owner_match,catalog_key,title_type,tvdb,imdb"

const (
	distinctSourceFirstSQL = `SELECT source FROM vault_releases WHERE dead=0 ORDER BY source ASC LIMIT 1`
	distinctSourceNextSQL  = `SELECT source FROM vault_releases WHERE dead=0 AND source>? ORDER BY source ASC LIMIT 1`
)

func scan(row interface{ Scan(...any) error }) (Entry, error) {
	return scanEntry(row)
}

func scanEntry(row interface{ Scan(...any) error }, extra ...any) (Entry, error) {
	var x Entry
	var added, used, health int64
	var raw string
	var private, ownerMatch int
	e := row.Scan(append([]any{&x.Key, &x.Kind, &x.Name, &x.TitleKey, &x.Binding.IDs.TMDB, &x.Year, &x.Season, &x.Episode, &x.Size, &x.Segments, &x.Source, &added, &used, &x.Uses, &x.Health, &health, &private, &x.ProfileFP, &raw, &x.CacheID, &ownerMatch, &x.Binding.Key, &x.Binding.Type, &x.Binding.IDs.TVDB, &x.Binding.IDs.IMDB}, extra...)...)
	x.OwnerMatch = ownerMatch != 0
	if errors.Is(e, sql.ErrNoRows) {
		return x, ErrNotFound
	}
	if e != nil {
		return x, e
	}
	x.Private = private != 0
	x.Added = time.Unix(added, 0)
	x.LastUsed = time.Unix(used, 0)
	if health != 0 {
		x.HealthAt = time.Unix(health, 0)
	}
	e = json.Unmarshal([]byte(raw), &x.Info)
	return x, e
}

type pageRow struct {
	entry    Entry
	nameSort string
}

func scanPageRow(row interface{ Scan(...any) error }) (pageRow, error) {
	var out pageRow
	var added, used, health int64
	var raw string
	var private, ownerMatch int
	e := row.Scan(&out.entry.Key, &out.entry.Kind, &out.entry.Name, &out.entry.TitleKey, &out.entry.Binding.IDs.TMDB, &out.entry.Year, &out.entry.Season, &out.entry.Episode, &out.entry.Size, &out.entry.Segments, &out.entry.Source, &added, &used, &out.entry.Uses, &out.entry.Health, &health, &private, &out.entry.ProfileFP, &raw, &out.entry.CacheID, &ownerMatch, &out.entry.Binding.Key, &out.entry.Binding.Type, &out.entry.Binding.IDs.TVDB, &out.entry.Binding.IDs.IMDB, &out.nameSort)
	out.entry.OwnerMatch = ownerMatch != 0
	if errors.Is(e, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	if e != nil {
		return out, e
	}
	out.entry.Private = private != 0
	out.entry.Added = time.Unix(added, 0)
	out.entry.LastUsed = time.Unix(used, 0)
	if health != 0 {
		out.entry.HealthAt = time.Unix(health, 0)
	}
	e = json.Unmarshal([]byte(raw), &out.entry.Info)
	return out, e
}

// SpeedSampleKeys returns a bounded window of recent NZBs, largest first.
func (v *library) SpeedSampleKeys(ctx context.Context) ([]Key, error) {
	rows, err := v.DB.QueryContext(ctx, `SELECT key FROM (
        SELECT key,size,added FROM vault_releases r
        WHERE kind='usenet' AND dead=0 AND segments>0 AND NOT (`+pluginNZBKeyPredicate+`)
        ORDER BY added DESC,key LIMIT 32
    ) recent ORDER BY size DESC,added DESC,key LIMIT 4`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []Key
	for rows.Next() {
		var k Key
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

func (v *library) Entry(ctx context.Context, k Key) (Entry, error) {
	var scope string
	x, e := scanEntry(v.DB.QueryRowContext(ctx, "SELECT "+columns+",outcome_scope FROM vault_releases WHERE key=? AND dead=0", k), &scope)
	x.Scope = scope
	return x, e
}
func (v *library) entries(ctx context.Context, where string, args ...any) ([]Entry, error) {
	return v.queryEntries(ctx, "SELECT "+columns+" FROM vault_releases WHERE dead=0 AND "+where, args...)
}
func (v *library) queryEntries(ctx context.Context, query string, args ...any) ([]Entry, error) {
	rows, e := v.DB.QueryContext(ctx, query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		x, e := scan(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
func (v *library) queryPageRows(ctx context.Context, query string, args ...any) ([]pageRow, error) {
	rows, e := v.DB.QueryContext(ctx, query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []pageRow
	for rows.Next() {
		x, e := scanPageRow(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
func (v *library) Search(ctx context.Context, r core.SearchRequest) ([]Entry, error) {
	q, a := vaultSearchScopeFor(r).predicate()
	return v.entries(ctx, q+" ORDER BY last_used DESC,key", a...)
}

type vaultSearchScope struct {
	binding TitleBinding
	name    string
	year    int
	season  int
	episode int
}

func vaultSearchScopeFor(r core.SearchRequest) vaultSearchScope {
	scope := vaultSearchScope{binding: BindingForSearch(r), name: releaseparse.NormalizeTitle(r.Title), year: r.Year}
	if r.Episode > 0 {
		scope.season, scope.episode = r.Season, r.Episode
	}
	return scope
}

func (s vaultSearchScope) predicate() (string, []any) {
	q, a := matchBinding(s.binding, s.name, s.year, false)
	if s.episode > 0 {
		q += ` AND (
			(season=? AND episode=?)
			OR EXISTS(SELECT 1 FROM vault_members m WHERE m.key=vault_releases.key AND m.season=? AND m.episode=?)
			OR EXISTS(SELECT 1 FROM vault_member_episodes m WHERE m.key=vault_releases.key AND m.season=? AND m.episode=?)
		)`
		a = append(a, s.season, s.episode, s.season, s.episode, s.season, s.episode)
	}
	return q, a
}

func (v *library) buildListQuery(ctx context.Context, q string, k Kind, h *Health, limit int, cursor string) (string, []any, error) {
	plan, err := v.resolveSearchPlan(ctx, q)
	if err != nil {
		return "", nil, err
	}
	where := append([]string{"dead=0", "key>?"}, plan.whereParts...)
	a := append([]any{cursor}, plan.args...)
	if k != "" {
		where = append(where, "kind=?")
		a = append(a, k)
	}
	if h != nil {
		where = append(where, "health=?")
		a = append(a, *h)
	}
	if limit <= 0 {
		limit = 100
	}
	query := "SELECT " + columns + " FROM " + plan.fromSQL + " WHERE " + strings.Join(where, " AND ") + " ORDER BY key LIMIT ?"
	a = append(a, limit)
	return query, a, nil
}

func (v *library) List(ctx context.Context, q string, k Kind, h *Health, limit int, cursor string) ([]Entry, error) {
	query, args, err := v.buildListQuery(ctx, q, k, h, limit, cursor)
	if err != nil {
		return nil, err
	}
	return v.queryEntries(ctx, query, args...)
}

type listCursor struct {
	Sort ListSort `json:"s"`
	Desc bool     `json:"d"`
	Key  Key      `json:"k"`
	Str  string   `json:"v,omitempty"`
	Int  int64    `json:"n,omitempty"`
}

func encodeListCursor(c listCursor) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeListCursor(token string) (listCursor, error) {
	var c listCursor
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return c, ErrInvalidCursor
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, ErrInvalidCursor
	}
	return c, nil
}

func cursorForEntry(sortBy ListSort, desc bool, e Entry, nameSort string, names map[string]string) listCursor {
	c := listCursor{Sort: sortBy, Desc: desc, Key: e.Key}
	switch sortBy {
	case SortLastUsed:
		c.Int = e.LastUsed.Unix()
	case SortAdded:
		c.Int = e.Added.Unix()
	case SortSize:
		c.Int = e.Size
	case SortUses:
		c.Int = int64(e.Uses)
	case SortHealth:
		c.Int = int64(e.Health)
	case SortKind:
		c.Str = string(e.Kind)
	case SortName:
		c.Str = nameSort
	case SortSource:
		c.Str = sourceSortKey(e.Source, names)
	}
	return c
}

func parseListPageParams(q ListQuery) (ListSort, *listCursor, int, error) {
	sortBy, ok := ParseListSort(string(q.Sort))
	if !ok {
		return "", nil, 0, errors.New("vault: invalid sort")
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	var cur *listCursor
	if q.Cursor != "" {
		decoded, err := decodeListCursor(q.Cursor)
		if err != nil || decoded.Sort != sortBy || decoded.Desc != q.Desc || decoded.Key == "" {
			return "", nil, 0, ErrInvalidCursor
		}
		cur = &decoded
	}
	return sortBy, cur, limit, nil
}

func (v *library) buildListPageQuery(ctx context.Context, q ListQuery) (string, []any, ListSort, int, error) {
	sortBy, cur, limit, err := parseListPageParams(q)
	if err != nil {
		return "", nil, "", 0, err
	}
	dirSQL, cmpOp := "ASC", ">"
	if q.Desc {
		dirSQL, cmpOp = "DESC", "<"
	}
	plan, err := v.resolveSearchPlan(ctx, q.Q)
	if err != nil {
		return "", nil, "", 0, err
	}
	nameSortCol := "name_sort"
	if plan.useFTS {
		nameSortCol = "vault_releases.name_sort"
	}
	nameSortCol = v.nameSortSQL(ctx, nameSortCol)
	where := append([]string{"dead=0"}, plan.whereParts...)
	args := append([]any(nil), plan.args...)
	if q.Kind != "" {
		where = append(where, "kind=?")
		args = append(args, q.Kind)
	}
	if q.Health != nil {
		where = append(where, "health=?")
		args = append(args, *q.Health)
	}
	selectCols := columns
	var orderExpr string
	switch sortBy {
	case SortLastUsed:
		orderExpr = "last_used"
		if cur != nil {
			where = append(where, "(last_used, key) "+cmpOp+" (?, ?)")
			args = append(args, cur.Int, cur.Key)
		}
	case SortAdded:
		orderExpr = "added"
		if cur != nil {
			where = append(where, "(added, key) "+cmpOp+" (?, ?)")
			args = append(args, cur.Int, cur.Key)
		}
	case SortSize:
		orderExpr = "size"
		if cur != nil {
			where = append(where, "(size, key) "+cmpOp+" (?, ?)")
			args = append(args, cur.Int, cur.Key)
		}
	case SortUses:
		orderExpr = "uses"
		if cur != nil {
			where = append(where, "(uses, key) "+cmpOp+" (?, ?)")
			args = append(args, cur.Int, cur.Key)
		}
	case SortHealth:
		orderExpr = "health"
		if cur != nil {
			where = append(where, "(health, key) "+cmpOp+" (?, ?)")
			args = append(args, cur.Int, cur.Key)
		}
	case SortKind:
		orderExpr = "kind"
		if cur != nil {
			where = append(where, "(kind, key) "+cmpOp+" (?, ?)")
			args = append(args, cur.Str, cur.Key)
		}
	case SortName:
		selectCols = columns + "," + nameSortCol
		orderExpr = nameSortCol
		if cur != nil {
			where = append(where, "("+nameSortCol+", key) "+cmpOp+" (?, ?)")
			args = append(args, cur.Str, cur.Key)
		}
	}
	query := "SELECT " + selectCols + " FROM " + plan.fromSQL + " WHERE " + strings.Join(where, " AND ") + " ORDER BY " + orderExpr + " " + dirSQL + ", key " + dirSQL + " LIMIT ?"
	args = append(args, limit+1)
	return query, args, sortBy, limit, nil
}

type sourceBucket struct {
	label   string
	sources []string
}

func groupSourceBuckets(rawSources []string, names map[string]string, desc bool) []sourceBucket {
	byLabel := make(map[string][]string, len(rawSources))
	for _, raw := range rawSources {
		label := sourceSortKey(raw, names)
		byLabel[label] = append(byLabel[label], raw)
	}
	buckets := make([]sourceBucket, 0, len(byLabel))
	for label, srcs := range byLabel {
		buckets = append(buckets, sourceBucket{label: label, sources: srcs})
	}
	slices.SortFunc(buckets, func(a, b sourceBucket) int {
		cmp := strings.Compare(a.label, b.label)
		if desc {
			return -cmp
		}
		return cmp
	})
	return buckets
}

// distinctSources walks vault_list_source via loose index skip-scan (one index
// point-seek per distinct source value, independent of vault size).
func (v *library) distinctSources(ctx context.Context) ([]string, error) {
	var first string
	err := v.DB.QueryRowContext(ctx, distinctSourceFirstSQL).Scan(&first)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := []string{first}
	last := first
	for {
		var next string
		err := v.DB.QueryRowContext(ctx, distinctSourceNextSQL, last).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, next)
		last = next
	}
}

func (v *library) buildSourceBucketQueryWithPlan(plan searchPlan, src string, afterKey Key, q ListQuery, limit int) (string, []any) {
	dirSQL, cmpOp, boundOp := "ASC", ">", "<="
	if q.Desc {
		dirSQL, cmpOp, boundOp = "DESC", "<", ">="
	}
	// Pin source with range bounds rather than source=? so PostgreSQL keeps
	// (source, key) in query_pathkeys instead of stripping source via constant
	// equivalence and walking vault_releases_pkey. Both PostgreSQL and SQLite
	// match the dead=0 partial-index predicate literally and seek vault_list_source
	// in (source, key) order without a sort.
	var where []string
	var args []any
	if afterKey != "" {
		where = []string{"dead=0", "(source, key) " + cmpOp + " (?, ?)", "source" + boundOp + "?"}
		args = []any{src, afterKey, src}
	} else {
		where = []string{"dead=0", "source>=?", "source<=?"}
		args = []any{src, src}
	}
	where = append(where, plan.whereParts...)
	args = append(args, plan.args...)
	if q.Kind != "" {
		where = append(where, "kind=?")
		args = append(args, q.Kind)
	}
	if q.Health != nil {
		where = append(where, "health=?")
		args = append(args, *q.Health)
	}
	query := "SELECT " + columns + " FROM " + plan.fromSQL + " WHERE " + strings.Join(where, " AND ") + " ORDER BY source " + dirSQL + ", key " + dirSQL + " LIMIT ?"
	args = append(args, limit)
	return query, args
}

func (v *library) buildSourceBucketQuery(ctx context.Context, src string, afterKey Key, q ListQuery, limit int) (string, []any, error) {
	plan, err := v.resolveSourceSearchPlan(ctx, q.Q, sourceSearchProbeLimit)
	if err != nil {
		return "", nil, err
	}
	query, args := v.buildSourceBucketQueryWithPlan(plan, src, afterKey, q, limit)
	return query, args, nil
}

func (v *library) buildSourceSingleShotQuery(plan searchPlan, q ListQuery) (string, []any) {
	where := append([]string{"dead=0"}, plan.whereParts...)
	args := append([]any(nil), plan.args...)
	if q.Kind != "" {
		where = append(where, "kind=?")
		args = append(args, q.Kind)
	}
	if q.Health != nil {
		where = append(where, "health=?")
		args = append(args, *q.Health)
	}
	query := "SELECT vault_releases.key, vault_releases.source FROM " + plan.fromSQL + " WHERE " + strings.Join(where, " AND ")
	return query, args
}

func (v *library) entriesByKeys(ctx context.Context, keys []Key, kind Kind, health *Health) (map[Key]Entry, error) {
	out := make(map[Key]Entry, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	const chunkSize = 500
	for start := 0; start < len(keys); start += chunkSize {
		end := start + chunkSize
		if end > len(keys) {
			end = len(keys)
		}
		chunk := keys[start:end]
		var b strings.Builder
		b.WriteString("SELECT ")
		b.WriteString(columns)
		b.WriteString(" FROM vault_releases WHERE dead=0 AND key IN (")
		args := make([]any, 0, len(chunk)+2)
		for i, k := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args = append(args, k)
		}
		b.WriteByte(')')
		if kind != "" {
			b.WriteString(" AND kind=?")
			args = append(args, kind)
		}
		if health != nil {
			b.WriteString(" AND health=?")
			args = append(args, *health)
		}
		rows, err := v.queryEntries(ctx, b.String(), args...)
		if err != nil {
			return nil, err
		}
		for _, e := range rows {
			out[e.Key] = e
		}
	}
	return out, nil
}

func compareSourcedKeyAsc(a, b sourcedKey) int {
	if cmp := strings.Compare(a.label, b.label); cmp != 0 {
		return cmp
	}
	return strings.Compare(string(a.key), string(b.key))
}

func sourceNamesFingerprint(names map[string]string) string {
	if len(names) == 0 {
		return ""
	}
	keys := make([]string, 0, len(names))
	for k := range names {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(strconv.Itoa(len(k)))
		b.WriteByte(':')
		b.WriteString(k)
		b.WriteByte('=')
		val := names[k]
		b.WriteString(strconv.Itoa(len(val)))
		b.WriteByte(':')
		b.WriteString(val)
		b.WriteByte(';')
	}
	return b.String()
}

func makeSourceSortCacheKey(q ListQuery) sourceSortCacheKey {
	k := sourceSortCacheKey{
		foldedQ:    foldNameSort(q.Q),
		kind:       q.Kind,
		sourceHash: sourceNamesFingerprint(q.SourceNames),
	}
	if q.Health != nil {
		k.hasHealth = true
		k.health = *q.Health
	}
	return k
}

func (v *library) storeSourceSortKeys(key sourceSortCacheKey, items []sourcedKey, localGen, dbGen uint64) {
	now := time.Now()
	v.sourceCacheMu.Lock()
	defer v.sourceCacheMu.Unlock()
	if v.searchProbeGen.Load() != localGen {
		return
	}
	if v.sourceCache == nil {
		v.sourceCache = make(map[sourceSortCacheKey]sourceSortCacheEntry, sourceSortCacheMaxEntries)
	}
	for k, ent := range v.sourceCache {
		if ent.localGen != localGen || ent.dbGen != dbGen {
			v.sourceCacheRows -= len(ent.items)
			delete(v.sourceCache, k)
		}
	}
	if prev, ok := v.sourceCache[key]; ok {
		v.sourceCacheRows -= len(prev.items)
		delete(v.sourceCache, key)
	}
	for len(v.sourceCache) >= sourceSortCacheMaxEntries || (len(v.sourceCache) > 0 && v.sourceCacheRows+len(items) > sourceSortCacheMaxRows) {
		var oldestKey sourceSortCacheKey
		var oldestTime time.Time
		first := true
		for k, ent := range v.sourceCache {
			if first || ent.lastUsed.Before(oldestTime) {
				oldestKey = k
				oldestTime = ent.lastUsed
				first = false
			}
		}
		v.sourceCacheRows -= len(v.sourceCache[oldestKey].items)
		delete(v.sourceCache, oldestKey)
	}
	v.sourceCache[key] = sourceSortCacheEntry{
		items:    items,
		localGen: localGen,
		dbGen:    dbGen,
		lastUsed: now,
	}
	v.sourceCacheRows += len(items)
}

func (v *library) dropSourceSortCacheKey(key sourceSortCacheKey) {
	v.sourceCacheMu.Lock()
	if prev, ok := v.sourceCache[key]; ok {
		v.sourceCacheRows -= len(prev.items)
		delete(v.sourceCache, key)
	}
	v.sourceCacheMu.Unlock()
}

func (v *library) loadSourceSortKeys(ctx context.Context, plan searchPlan, q ListQuery, dbGen uint64, hasDBGen, allowCache bool) ([]sourcedKey, error) {
	localGen := v.searchProbeGen.Load()
	var key sourceSortCacheKey
	if hasDBGen && allowCache {
		key = makeSourceSortCacheKey(q)
		now := time.Now()
		v.sourceCacheMu.Lock()
		if ent, ok := v.sourceCache[key]; ok {
			if ent.localGen == localGen && ent.dbGen == dbGen {
				ent.lastUsed = now
				v.sourceCache[key] = ent
				items := ent.items
				v.sourceCacheMu.Unlock()
				return items, nil
			}
			v.sourceCacheRows -= len(ent.items)
			delete(v.sourceCache, key)
		}
		v.sourceCacheMu.Unlock()
	}

	query, args := v.buildSourceSingleShotQuery(plan, q)
	rows, err := v.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	labelByRaw := make(map[string]string, 16)
	var items []sourcedKey
	for rows.Next() {
		var k Key
		var src string
		if err := rows.Scan(&k, &src); err != nil {
			return nil, err
		}
		label, ok := labelByRaw[src]
		if !ok {
			label = sourceSortKey(src, q.SourceNames)
			labelByRaw[src] = label
		}
		items = append(items, sourcedKey{key: k, label: label})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	slices.SortFunc(items, compareSourcedKeyAsc)

	if hasDBGen && allowCache && len(items) <= sourceSortCacheMaxRows && v.searchProbeGen.Load() == localGen {
		if afterGen, ok := v.dbSearchGen(ctx); ok && afterGen == dbGen {
			v.storeSourceSortKeys(key, items, localGen, dbGen)
		}
	}
	return items, nil
}

// listPageBySourceSingleShot loads (or reuses from the bounded DB-generation-keyed
// cache) the ASC-sorted (key, source) match set (< sourceSearchProbeLimit rows),
// binary-searches to the cursor for either ASC or DESC, and hydrates only the
// winning page's full rows while re-verifying existence, filters, and sort label.
func (v *library) listPageBySourceSingleShot(ctx context.Context, plan searchPlan, q ListQuery, cur *listCursor, limit int, dbGen uint64, hasDBGen bool) (ListPageResult, error) {
	foldedQ := foldNameSort(q.Q)
	for attempt := 0; attempt < 2; attempt++ {
		allowCache := attempt == 0
		items, err := v.loadSourceSortKeys(ctx, plan, q, dbGen, hasDBGen, allowCache)
		if err != nil {
			return ListPageResult{}, err
		}
		if len(items) == 0 {
			return ListPageResult{}, nil
		}
		var pageItems []sourcedKey
		var hasMore bool
		if !q.Desc {
			start := 0
			if cur != nil {
				idx, found := slices.BinarySearchFunc(items, sourcedKey{key: cur.Key, label: cur.Str}, compareSourcedKeyAsc)
				if found {
					idx++
				}
				start = idx
			}
			if start >= len(items) {
				return ListPageResult{}, nil
			}
			rem := len(items) - start
			hasMore = rem > limit
			take := min(limit, rem)
			pageItems = items[start : start+take]
		} else {
			end := len(items)
			if cur != nil {
				end, _ = slices.BinarySearchFunc(items, sourcedKey{key: cur.Key, label: cur.Str}, compareSourcedKeyAsc)
			}
			if end <= 0 {
				return ListPageResult{}, nil
			}
			hasMore = end > limit
			take := min(limit, end)
			pageItems = make([]sourcedKey, take)
			for i := 0; i < take; i++ {
				pageItems[i] = items[end-1-i]
			}
		}
		keys := make([]Key, len(pageItems))
		for i, item := range pageItems {
			keys[i] = item.key
		}
		byKey, err := v.entriesByKeys(ctx, keys, q.Kind, q.Health)
		if err != nil {
			return ListPageResult{}, err
		}
		out := make([]Entry, 0, len(pageItems))
		stale := false
		for _, item := range pageItems {
			e, ok := byKey[item.key]
			if !ok {
				stale = true
				continue
			}
			if (q.Kind != "" && e.Kind != q.Kind) ||
				(q.Health != nil && e.Health != *q.Health) ||
				sourceSortKey(e.Source, q.SourceNames) != item.label ||
				(foldedQ != "" && !strings.Contains(foldNameSort(e.Name), foldedQ)) {
				stale = true
				continue
			}
			out = append(out, e)
		}
		if stale && attempt == 0 {
			if hasDBGen {
				v.dropSourceSortCacheKey(makeSourceSortCacheKey(q))
			}
			continue
		}
		var next string
		if hasMore && len(out) > 0 {
			last := out[len(out)-1]
			next, err = encodeListCursor(listCursor{
				Sort: SortSource,
				Desc: q.Desc,
				Key:  last.Key,
				Str:  sourceSortKey(last.Source, q.SourceNames),
			})
			if err != nil {
				return ListPageResult{}, err
			}
		}
		return ListPageResult{Entries: out, NextCursor: next}, nil
	}
	return ListPageResult{}, nil
}

func (v *library) listPageBySource(ctx context.Context, q ListQuery, cur *listCursor, limit int) (ListPageResult, error) {
	dbGen, hasDBGen := v.dbSearchGen(ctx)
	plan, err := v.resolveSourceSearchPlanWithGen(ctx, q.Q, sourceSearchProbeLimit, dbGen, hasDBGen)
	if err != nil {
		return ListPageResult{}, err
	}
	if plan.singleShot {
		return v.listPageBySourceSingleShot(ctx, plan, q, cur, limit, dbGen, hasDBGen)
	}
	rawSources, err := v.distinctSources(ctx)
	if err != nil {
		return ListPageResult{}, err
	}
	if len(rawSources) == 0 {
		return ListPageResult{}, nil
	}
	buckets := groupSourceBuckets(rawSources, q.SourceNames, q.Desc)
	need := limit + 1
	out := make([]Entry, 0, need)
	for _, bucket := range buckets {
		if cur != nil {
			if !q.Desc && bucket.label < cur.Str {
				continue
			}
			if q.Desc && bucket.label > cur.Str {
				continue
			}
		}
		rem := need - len(out)
		if rem <= 0 {
			break
		}
		var afterKey Key
		if cur != nil && bucket.label == cur.Str {
			afterKey = cur.Key
		}
		var batch []Entry
		if len(bucket.sources) == 1 {
			query, args := v.buildSourceBucketQueryWithPlan(plan, bucket.sources[0], afterKey, q, rem)
			batch, err = v.queryEntries(ctx, query, args...)
			if err != nil {
				return ListPageResult{}, err
			}
		} else {
			for _, src := range bucket.sources {
				query, args := v.buildSourceBucketQueryWithPlan(plan, src, afterKey, q, rem)
				rows, err := v.queryEntries(ctx, query, args...)
				if err != nil {
					return ListPageResult{}, err
				}
				batch = append(batch, rows...)
			}
			slices.SortFunc(batch, func(a, b Entry) int {
				cmp := strings.Compare(string(a.Key), string(b.Key))
				if q.Desc {
					return -cmp
				}
				return cmp
			})
			if len(batch) > rem {
				batch = batch[:rem]
			}
		}
		out = append(out, batch...)
		if len(out) >= need {
			break
		}
	}
	var next string
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next, err = encodeListCursor(listCursor{
			Sort: SortSource,
			Desc: q.Desc,
			Key:  last.Key,
			Str:  sourceSortKey(last.Source, q.SourceNames),
		})
		if err != nil {
			return ListPageResult{}, err
		}
	}
	return ListPageResult{Entries: out, NextCursor: next}, nil
}

func (v *library) ListPage(ctx context.Context, q ListQuery) (ListPageResult, error) {
	sortBy, cur, limit, err := parseListPageParams(q)
	if err != nil {
		return ListPageResult{}, err
	}
	if sortBy == SortSource {
		return v.listPageBySource(ctx, q, cur, limit)
	}
	query, args, sortBy, limit, err := v.buildListPageQuery(ctx, q)
	if err != nil {
		return ListPageResult{}, err
	}
	if sortBy == SortName {
		rows, err := v.queryPageRows(ctx, query, args...)
		if err != nil {
			return ListPageResult{}, err
		}
		var next string
		if len(rows) > limit {
			rows = rows[:limit]
			last := rows[limit-1]
			next, err = encodeListCursor(cursorForEntry(sortBy, q.Desc, last.entry, last.nameSort, q.SourceNames))
			if err != nil {
				return ListPageResult{}, err
			}
		}
		entries := make([]Entry, len(rows))
		for i, row := range rows {
			entries[i] = row.entry
		}
		return ListPageResult{Entries: entries, NextCursor: next}, nil
	}
	entries, err := v.queryEntries(ctx, query, args...)
	if err != nil {
		return ListPageResult{}, err
	}
	var next string
	if len(entries) > limit {
		entries = entries[:limit]
		next, err = encodeListCursor(cursorForEntry(sortBy, q.Desc, entries[limit-1], "", q.SourceNames))
		if err != nil {
			return ListPageResult{}, err
		}
	}
	return ListPageResult{Entries: entries, NextCursor: next}, nil
}

func (v *library) ByAlias(ctx context.Context, i, id string) (Key, bool, error) {
	var k Key
	e := v.DB.QueryRowContext(ctx, `SELECT a.key FROM vault_aliases a JOIN vault_releases r ON a.key=r.key WHERE a.indexer_id=? AND a.release_id=? AND (r.dead=0 OR (r.kind='usenet' AND r.dead NOT IN (?,?,?)))`, i, id, quotaEvicted, rejectedDead, rejectedEvicted).Scan(&k)
	if errors.Is(e, sql.ErrNoRows) {
		return "", false, nil
	}
	return k, e == nil, e
}

// Include historical tombstones so a missing pack cannot trigger another grab.
func (v *library) ByNZBName(ctx context.Context, name string, size int64) (Key, bool, error) {
	var key Key
	var matches int
	err := v.DB.QueryRowContext(ctx, `SELECT COALESCE(min(key),''),count(*) FROM
		(SELECT key FROM vault_releases r WHERE kind='usenet' AND dead NOT IN (?,?,?) AND name=? AND size=? AND NOT (`+pluginNZBKeyPredicate+`) LIMIT 2) matches`, quotaEvicted, rejectedDead, rejectedEvicted, name, size).Scan(&key, &matches)
	return key, err == nil && matches == 1, err
}

func (v *library) ByAliases(ctx context.Context, aliases []Alias) (Known, bool, error) {
	var k Known
	if len(aliases) == 0 {
		return k, false, nil
	}
	match, args := make([]string, len(aliases)), make([]any, 0, 2*len(aliases))
	for i, a := range aliases {
		match[i] = "(a.indexer_id=? AND a.release_id=?)"
		args = append(args, a.Indexer, a.ID)
	}
	// A Dead a check proved on the current providers ranks below a good
	// record, evicted or not, and above a rejection.
	cur := v.providerScope()
	sticky := `(r.health=` + strconv.Itoa(int(HealthDead)) + ` AND r.outcome_scope<>'' AND r.outcome_scope=?)`
	rows, e := v.DB.QueryContext(ctx, `SELECT r.key,r.dead,r.outcome_reason,CASE WHEN `+sticky+` THEN 1 ELSE 0 END,a.indexer_id,a.release_id FROM vault_aliases a JOIN vault_releases r ON a.key=r.key
		WHERE (`+strings.Join(match, " OR ")+`) AND (r.dead=0 OR r.kind IN ('usenet','`+kindRejected+`'))
		ORDER BY CASE WHEN r.dead=0 AND `+sticky+` THEN 2 WHEN r.dead=0 THEN 0 WHEN r.dead=2 THEN 1 WHEN r.dead=3 THEN 3 WHEN r.dead=4 THEN 4 ELSE 5 END, r.key`,
		append(append([]any{cur}, args...), cur)...)
	if e != nil {
		return Known{}, false, e
	}
	defer rows.Close()
	for rows.Next() {
		var key Key
		var dead, sticky int
		var reason string
		var a Alias
		if e = rows.Scan(&key, &dead, &reason, &sticky, &a.Indexer, &a.ID); e != nil {
			return Known{}, false, e
		}
		if k.Key == "" {
			k.Key, k.State, k.Reason, k.DeadHere = key, OutcomeState(dead), reason, sticky == 1
		}
		if key == k.Key {
			k.Matched = append(k.Matched, a)
		}
	}
	if e = rows.Err(); e != nil || k.Key == "" {
		return Known{}, false, e
	}
	return k, true, nil
}

// AddAliases is background work: it queues behind the database's
// background writers and runs under the vault writer, as every other alias
// write does. Only a record still live gains aliases.
func (v *library) AddAliases(ctx context.Context, k Key, aliases []Alias) error {
	release, err := store.BackgroundWrite(ctx, v.DB)
	if err != nil {
		return err
	}
	defer release()
	return v.write(ctx, func(tx *sql.Tx) error {
		var live int
		if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM vault_releases WHERE key=? AND dead=0`, k).Scan(&live); e != nil || live == 0 {
			return e
		}
		now := v.Now().UnixNano()
		for _, a := range aliases {
			if _, e := tx.ExecContext(ctx, `INSERT INTO vault_aliases(indexer_id,release_id,key,added) VALUES(?,?,?,?)
			ON CONFLICT(indexer_id,release_id) DO NOTHING`, a.Indexer, a.ID, k, now); e != nil {
				return e
			}
		}
		return trimAddedAliases(ctx, tx, k)
	})
}

const outcomeColumns = `key,dead,health,outcome_reason,outcome_scope,added`

func scanOutcome(row *sql.Row) (Outcome, error) {
	var o Outcome
	var dead int
	var added int64
	e := row.Scan(&o.Key, &dead, &o.Health, &o.Reason, &o.Scope, &added)
	if errors.Is(e, sql.ErrNoRows) {
		return o, ErrNotFound
	}
	// The states number like the dead column.
	o.State, o.Added = OutcomeState(dead), time.Unix(added, 0)
	return o, e
}

func (v *library) Outcome(ctx context.Context, k Key) (Outcome, error) {
	return scanOutcome(v.DB.QueryRowContext(ctx, `SELECT `+outcomeColumns+` FROM vault_releases WHERE key=?`, k))
}

func (v *library) OutcomeByAlias(ctx context.Context, i, id string) (Outcome, bool, error) {
	o, e := scanOutcome(v.DB.QueryRowContext(ctx, `SELECT `+outcomeColumns+` FROM vault_releases
		WHERE key=(SELECT key FROM vault_aliases WHERE indexer_id=? AND release_id=?)`, i, id))
	if errors.Is(e, ErrNotFound) {
		return Outcome{}, false, nil
	}
	return o, e == nil, e
}

func (v *library) Kept(ctx context.Context, rels []core.Release) ([]bool, error) {
	keys, err := v.keysByPosition(ctx, rels)
	if err != nil {
		return nil, err
	}
	out := make([]bool, len(keys))
	for i, key := range keys {
		out[i] = key != ""
	}
	return out, nil
}

func (v *library) KeysFor(ctx context.Context, rels []core.Release) (map[string]Key, error) {
	keys, err := v.keysByPosition(ctx, rels)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Key)
	for i, key := range keys {
		if key != "" {
			out[rels[i].ID] = key
		}
	}
	return out, nil
}

func (v *library) keysByPosition(ctx context.Context, rels []core.Release) ([]Key, error) {
	out := make([]Key, len(rels))
	if len(rels) == 0 {
		return out, nil
	}
	var vals []string
	var a []any
	for pos, r := range rels {
		i := r.IndexerID
		if i == "" {
			i = LegacyAliasIndexer
		}
		base := r.ID
		if r.Target != nil && r.Target.PackID != "" {
			base = r.Target.PackID
		}
		k := KeyOf(r)
		if k == "" && strings.HasPrefix(r.ContentID, "nzb:") {
			k = Key(r.ContentID)
		}
		if k == "" && r.Protocol == core.ProtocolTorrent && strings.TrimSpace(r.InfoHash) != "" {
			k = TorrentKey(r.InfoHash)
		}
		vals = append(vals, "(CAST(? AS INTEGER),CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS TEXT))")
		a = append(a, pos, r.ID, i, k, base)
	}
	rows, e := v.DB.QueryContext(ctx, "WITH candidates(pos,id,idx,k,base) AS (VALUES "+strings.Join(vals, ",")+`)
		SELECT c.pos, r.key FROM candidates c
		LEFT JOIN vault_aliases a ON a.indexer_id=c.idx AND (a.release_id=c.id OR (c.base<>'' AND a.release_id=c.base))
		JOIN vault_releases r ON r.key=CASE WHEN a.key LIKE '`+pluginNZBKeyPrefix+`%' THEN a.key ELSE COALESCE(NULLIF(c.k,''),a.key) END
			OR (c.idx='vault' AND c.k='' AND c.base<>'' AND r.cache_id=c.base AND NOT (`+pluginNZBKeyPredicate+`))
		WHERE r.dead=0`, a...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var pos int
		var k Key
		if e = rows.Scan(&pos, &k); e != nil {
			return nil, e
		}
		if k != "" {
			out[pos] = k
		}
	}
	return out, rows.Err()
}

type vaultTracksRecord struct {
	FactsVersion int            `json:"factsVersion"`
	Info         core.MediaInfo `json:"info"`
}

func sanitizeVaultMedia(info core.MediaInfo) core.MediaInfo {
	c := core.CloneMediaInfo(info)
	c.Estimated = false
	c.Keyframes, c.KeyframesSource = nil, ""
	if len(c.Streams) > 0 {
		embedded := make([]core.StreamInfo, 0, len(c.Streams))
		for _, st := range c.Streams {
			if st.External {
				continue
			}
			embedded = append(embedded, st)
		}
		c.Streams = embedded
	}
	return c
}

func decodeVaultMedia(raw string) (core.MediaInfo, bool) {
	if raw == "" {
		return core.MediaInfo{}, false
	}
	var rec vaultTracksRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return core.MediaInfo{}, false
	}
	if rec.FactsVersion != core.ProbeFactsVersion || rec.Info.Estimated || rec.Info.Video() == nil {
		return core.MediaInfo{}, false
	}
	return rec.Info, true
}

func (v *library) Tracks(ctx context.Context, key Key, season, episode int) (core.MediaInfo, bool, error) {
	if key == "" {
		return core.MediaInfo{}, false, nil
	}
	// The database is shared by vault instances. Read the indexed row so
	// another instance's inserts, updates and deletes are visible here.
	var raw string
	err := v.DB.QueryRowContext(ctx, `SELECT info_json FROM vault_tracks WHERE key=? AND season=? AND episode=?`, key, season, episode).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return core.MediaInfo{}, false, nil
	}
	if err != nil {
		return core.MediaInfo{}, false, err
	}
	info, ok := decodeVaultMedia(raw)
	return info, ok, nil
}

func (v *library) TracksMany(ctx context.Context, targets []TrackTarget) (map[TrackTarget]core.MediaInfo, error) {
	out := make(map[TrackTarget]core.MediaInfo)
	for batch := range store.Chunks(targets, 300) {
		args := make([]any, 0, 3*len(batch))
		for _, target := range batch {
			args = append(args, target.Key, target.Season, target.Episode)
		}
		values := strings.TrimSuffix(strings.Repeat("(CAST(? AS TEXT),CAST(? AS INTEGER),CAST(? AS INTEGER)),", len(batch)), ",")
		rows, err := v.DB.QueryContext(ctx, `SELECT key, season, episode, info_json FROM vault_tracks
			WHERE (key, season, episode) IN (VALUES `+values+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var target TrackTarget
			var raw string
			if err = rows.Scan(&target.Key, &target.Season, &target.Episode, &raw); err != nil {
				break
			}
			if info, ok := decodeVaultMedia(raw); ok {
				out[target] = info
			}
		}
		closeErr := rows.Close()
		if err := errors.Join(err, rows.Err(), closeErr); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (v *library) SetTracks(ctx context.Context, key Key, season, episode int, info core.MediaInfo) error {
	if key == "" || info.Estimated || info.Video() == nil {
		return nil
	}
	clean := sanitizeVaultMedia(info)
	raw, err := json.Marshal(vaultTracksRecord{FactsVersion: core.ProbeFactsVersion, Info: clean})
	if err != nil {
		return err
	}
	_, err = v.DB.ExecContext(ctx, `INSERT INTO vault_tracks(key,season,episode,info_json,updated_at) VALUES(?,?,?,?,?)
		ON CONFLICT(key,season,episode) DO UPDATE SET info_json=excluded.info_json,updated_at=excluded.updated_at`,
		key, season, episode, string(raw), v.Now().Unix())
	return err
}

func (v *library) update(ctx context.Context, k Key, set string, a ...any) error {
	r, e := v.DB.ExecContext(ctx, "UPDATE vault_releases SET "+set+" WHERE key=? AND dead=0", append(a, k)...)
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if n == 0 && e == nil {
		return ErrNotFound
	}
	return e
}

// MarkHealth stores health that is not a scoped article check (playback
// outcomes, failover, debrid checks). It leaves a Dead seen on the current
// providers alone, proved by a check or seen mid-play; only a genuine
// healthy read (MarkHealthyRead) or a later check replaces one.
func (v *library) MarkHealth(ctx context.Context, k Key, h Health) error {
	_, err := v.markHealthStored(ctx, k, h)
	return err
}

// markHealthStored is MarkHealth, reporting whether the row was written.
func (v *library) markHealthStored(ctx context.Context, k Key, h Health) (bool, error) {
	return v.markUnscoped(ctx, k, h, stickyDead, v.stickyArgs()...)
}

func (v *library) MarkHealthIfUnchanged(ctx context.Context, observed Entry, h Health) (bool, error) {
	var healthAt int64
	if !observed.HealthAt.IsZero() {
		healthAt = observed.HealthAt.Unix()
	}
	result, err := v.DB.ExecContext(ctx, `UPDATE vault_releases SET health=?,health_at=?
		WHERE key=? AND dead=0 AND health=? AND health_at=?`,
		h, v.Now().Unix(), observed.Key, observed.Health, healthAt)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	v.healthChanged(ctx, observed.Key, h)
	return true, nil
}

func (v *library) healthChanged(ctx context.Context, k Key, h Health) {
	v.invalidateSearchProbeCache()
	if h == HealthDead && v.Events != nil {
		var kind, titleKey, releaseName string
		if v.DB != nil {
			_ = v.DB.QueryRowContext(ctx, `SELECT kind, title_key, name FROM vault_releases WHERE key=?`, k).Scan(&kind, &titleKey, &releaseName)
		}
		v.publishEvent(events.EventVaultRecordDead, events.VaultRecordDeadPayload{
			VaultKey:    string(k),
			Kind:        kind,
			TitleKey:    titleKey,
			ReleaseName: releaseName,
			Reason:      "health_check_failed",
		}, events.WithCorrelation(events.Correlation{TitleID: titleKey}))
	}
}
func (v *library) MarkChosen(ctx context.Context, k Key, fp string) error {
	return v.update(ctx, k, "profile_fp=?", fp)
}
func flag(b bool) int {
	if b {
		return 1
	}
	return 0
}
func (v *library) Touch(ctx context.Context, k Key, avoided bool) error {
	return v.update(ctx, k, "uses=uses+1,last_used=?,avoided=avoided+?", v.Now().Unix(), flag(avoided))
}
func (v *library) Purge(ctx context.Context, k Key) error {
	entry, err := v.Entry(ctx, k)
	if err != nil {
		return err
	}
	if entry.Kind == KindUsenet {
		return ErrNZBRetained
	}
	if err := v.update(ctx, k, "dead=1"); err != nil {
		return err
	}
	v.invalidateSearchProbeCache()
	_, _ = v.DB.ExecContext(ctx, `DELETE FROM vault_tracks WHERE key=?`, k)
	return nil
}
func (v *library) Stats(ctx context.Context) (Stats, error) {
	s := Stats{CapBytes: v.capBytes()}
	if !v.libraryReady(ctx, libraryCountsBackfill) {
		// The totals are still being counted after an upgrade: count the
		// releases, as v0.4.1 did.
		e := v.DB.QueryRowContext(ctx, `SELECT count(CASE WHEN dead=0 THEN 1 END),COALESCE(sum(CASE WHEN dead=0 THEN len ELSE 0 END),0),
			COALESCE(sum(avoided),0),COALESCE(sum(searches_avoided),0),count(DISTINCT CASE WHEN dead=0 THEN `+libraryTitleKey+` END)
			FROM vault_releases WHERE NOT (`+pluginNZBKeyFilter+`)`).
			Scan(&s.Releases, &s.Bytes, &s.GrabsAvoided, &s.SearchesAvoided, &s.Titles)
		return s, e
	}
	// The overview tracks the main vault quota. A title shared with an
	// indexer record still belongs in these totals.
	e := v.DB.QueryRowContext(ctx, `WITH plugin_groups AS (
		SELECT `+libraryTitleKey+` AS title_group,
		 count(CASE WHEN dead=0 THEN 1 END) AS releases,
		 sum(CASE WHEN dead=0 THEN len ELSE 0 END) AS bytes,
		 sum(avoided) AS grabs, sum(searches_avoided) AS searches
		FROM vault_releases WHERE `+pluginNZBKeyFilter+` GROUP BY 1
	), plugin_totals AS (
		SELECT COALESCE(sum(p.releases),0) AS releases, COALESCE(sum(p.bytes),0) AS bytes,
		 COALESCE(sum(p.grabs),0) AS grabs, COALESCE(sum(p.searches),0) AS searches,
		 count(CASE WHEN p.releases=c.releases THEN 1 END) AS titles
		FROM plugin_groups p LEFT JOIN vault_library_counts c ON c.title_key=p.title_group
	)
	SELECT s.releases-p.releases,s.bytes-p.bytes,s.grabs-p.grabs,s.searches-p.searches,s.titles-p.titles
	FROM vault_library_stats s CROSS JOIN plugin_totals p WHERE s.id=1`).
		Scan(&s.Releases, &s.Bytes, &s.GrabsAvoided, &s.SearchesAvoided, &s.Titles)
	return s, e
}

func (v *library) SearchAvoided(ctx context.Context, k Key) error {
	return v.update(ctx, k, "searches_avoided=searches_avoided+1")
}
