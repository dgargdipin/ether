package app

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// sampleIndex is the manifest index the repair tests drop, copy and
// rebuild: a plain, non-unique index of a core catalogue table, the same on
// both backends. A manifest change that removes it changes only this line.
var sampleIndex = repairSample{name: "catalog_credits_person_kind", table: "catalog_credits", columns: []string{"person_tmdb", "kind", "key"}}

type repairSample struct {
	name, table string
	columns     []string // at least three
}

// create builds the index as the schema does.
func (s repairSample) create() string {
	return "CREATE INDEX " + s.name + " ON " + s.table + "(" + strings.Join(s.columns, ",") + ")"
}

// copyPostgres is the same index under another name, written the way
// PostgreSQL may show it: a quoted column and an explicit ASC.
func (s repairSample) copyPostgres(name string) string {
	c := s.columns
	return "CREATE INDEX " + name + " ON " + s.table + ` USING btree ("` + c[0] + `", ` + c[1] + " ASC, " + strings.Join(c[2:], ", ") + ")"
}

// copySQLite is the same index under another name, with other spacing.
func (s repairSample) copySQLite(name string) string {
	c := s.columns
	return "CREATE INDEX " + name + " ON " + s.table + " ( " + c[0] + " , " + strings.Join(c[1:], ", ") + " )"
}

// otherColumns is an index of the same columns in another order.
func (s repairSample) otherColumns(name string) string {
	c := append([]string{s.columns[1], s.columns[0]}, s.columns[2:]...)
	return "CREATE INDEX " + name + " ON " + s.table + " (" + strings.Join(c, ", ") + ")"
}

// TestIndexManifests keeps internal/store's index manifests equal to the
// indexes a freshly migrated database has, with every component of the
// server registered (this package imports them all). The SQLite run checks
// the SQLite manifest, a run with ETHER_TEST_POSTGRES the PostgreSQL one.
// After a migration adds, drops or changes an index:
//
//	ETHER_UPDATE_INDEX_MANIFEST=1 go test ./internal/app -run TestIndexManifests
//
// once without and once with ETHER_TEST_POSTGRES.
func TestIndexManifests(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	indexes, err := store.SchemaIndexManifest(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if store.DialectOf(db) == store.Postgres {
		// The test server's pg_trgm lives in a schema of its own; the manifest
		// names the operator class whatever its schema (index_repair.go).
		for _, ix := range indexes {
			if bytes.Contains([]byte(ix.Def), []byte("gin_trgm_ops")) {
				t.Fatalf("index %s keeps a qualified trigram class: %s", ix.Name, ix.Def)
			}
		}
	}
	want, err := store.MarshalIndexManifest(indexes)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("..", "store", store.IndexManifestFile(store.DialectOf(db)))
	if os.Getenv("ETHER_UPDATE_INDEX_MANIFEST") != "" {
		if err := os.WriteFile(path, want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	have, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(have, want) {
		t.Fatalf("%s does not match the indexes of a freshly migrated %s database; regenerate it with ETHER_UPDATE_INDEX_MANIFEST=1 go test ./internal/app -run TestIndexManifests", path, store.DialectOf(db))
	}
}

// TestMissingIndexesRebuilt drops indexes the catalogue's title upsert
// triggers depend on, as an owner pruning "unused" indexes did, and checks
// that the repair finds exactly those and rebuilds them as they were.
func TestMissingIndexesRebuilt(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemoryOwnDatabase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// A fresh database lacks only what components build after start.
	baseline, err := store.MissingIndexes(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if store.DialectOf(db) == store.Postgres {
		if len(baseline) != 1 || baseline[0].Name != "plugin_item_members_by_member" {
			t.Fatalf("fresh database reports missing indexes %v", baseline)
		}
	} else if len(baseline) != 0 {
		t.Fatalf("fresh database reports missing indexes %v", baseline)
	}
	before, err := store.SchemaIndexManifest(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	dropped := []string{sampleIndex.name, "catalog_franchises_count", "catalog_titles_children"}
	for _, name := range dropped {
		if _, err := db.ExecContext(ctx, `DROP INDEX `+name); err != nil {
			t.Fatal(err)
		}
	}
	missing, err := store.MissingIndexes(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, ix := range missing {
		found[ix.Name] = true
	}
	for _, name := range dropped {
		if !found[name] {
			t.Fatalf("dropped index %s not reported missing: %v", name, missing)
		}
	}
	if len(found) != len(dropped)+len(baseline) {
		t.Fatalf("missing indexes %v, want %v plus %v", missing, dropped, baseline)
	}
	if n, err := store.RepairMissingIndexes(ctx, db, nil); err != nil || n != len(found) {
		t.Fatalf("repair: %d, %v", n, err)
	}
	if err := store.DrainOnlineWork(ctx, db); err != nil {
		t.Fatal(err)
	}
	if missing, err := store.MissingIndexes(ctx, db); err != nil || len(missing) != 0 {
		t.Fatalf("after repair: %v, %v", missing, err)
	}
	if status := store.IndexRepair(db); status.Pending() || status.Failed != "" {
		t.Fatalf("repair status %+v", status)
	}
	after, err := store.SchemaIndexManifest(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]store.ExpectedIndex{}
	for _, ix := range after {
		have[ix.Name] = ix
	}
	for _, ix := range before {
		if have[ix.Name] != ix {
			t.Fatalf("index %s rebuilt as %+v, was %+v", ix.Name, have[ix.Name], ix)
		}
	}
}

// TestMissingIndexesRebuiltOnAServerDatabase checks the repair on SQLite as
// a server opens its database: a file, whose upgrade the online work queue
// finished.
func TestMissingIndexesRebuiltOnAServerDatabase(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("SQLite only: a PostgreSQL server records every migration it applies")
	}
	ctx := context.Background()
	db := upgradedServerDatabase(t)
	defer db.Close()
	if current, err := store.IndexSchemaCurrent(ctx, db); err != nil || !current {
		t.Fatalf("a server database with every migration applied is not current (%v): the repair never runs", err)
	}
	if missing, err := store.MissingIndexes(ctx, db); err != nil || len(missing) != 0 {
		t.Fatalf("fresh server database reports missing indexes %v, %v", missing, err)
	}
	before := indexCount(t, db, "catalog_titles")
	if _, err := db.ExecContext(ctx, `DROP INDEX `+sampleIndex.name); err != nil {
		t.Fatal(err)
	}
	missing, err := store.MissingIndexes(ctx, db)
	if err != nil || len(missing) != 1 || missing[0].Name != sampleIndex.name {
		t.Fatalf("after dropping %s: missing %v, %v", sampleIndex.name, missing, err)
	}
	if n, err := store.RepairMissingIndexes(ctx, db, quietLog()); err != nil || n != 1 {
		t.Fatalf("repair: %d, %v", n, err)
	}
	if err := store.DrainOnlineWork(ctx, db); err != nil {
		t.Fatal(err)
	}
	if !sqliteIndexExists(t, db, sampleIndex.name) {
		t.Fatal(sampleIndex.name + " was not rebuilt")
	}
	if after := indexCount(t, db, "catalog_titles"); after != before {
		t.Fatalf("catalog_titles had %d indexes, has %d after the repair", before, after)
	}
	if status := store.IndexRepair(db); status.Pending() || status.Failed != "" || status.Rebuilding != "" {
		t.Fatalf("repair status %+v", status)
	}
}

// TestIndexesAfterStartWork runs the index work a server does after it
// starts (the popularity rank on both of its copies, the stored lexicon's
// indexes) and checks
// that the repair then expects exactly the schema it finds: every index
// built after start is registered (RegisterRuntimeIndex), and every index
// dropped after start has a rule (RegisterIndexRule), or the next repair
// would build it again.
func TestIndexesAfterStartWork(t *testing.T) {
	// No wall-clock budget: building the database and its indexes takes as
	// long as the machine needs. Each wait below ends on its event; a real
	// hang still ends at the go test -timeout, with every goroutine's stack.
	ctx := t.Context()
	var db *sql.DB
	if os.Getenv(store.TestPostgresEnv) != "" {
		var err error
		if db, err = store.OpenMemoryOwnDatabase(ctx); err != nil {
			t.Fatal(err)
		}
	} else {
		db = upgradedServerDatabase(t)
	}
	defer db.Close()
	d := store.DialectOf(db)
	cat, err := catalog.New(db, nil, config.Catalog{}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	cat.RunPostgresStoredLexicon(ctx)

	check := func(stage string) {
		t.Helper()
		if err := store.DrainOnlineWork(ctx, db); err != nil {
			t.Fatal(err)
		}
		if current, err := store.IndexSchemaCurrent(ctx, db); err != nil || !current {
			t.Fatalf("%s: the schema is not current (%v): nothing was compared", stage, err)
		}
		missing, err := store.MissingIndexes(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		for _, ix := range missing {
			// The plugin playlist lookup is the leader's to build after
			// start (pluginitems.ensurePlaylistIndex).
			if d != store.Postgres || ix.Name != "plugin_item_members_by_member" {
				t.Fatalf("%s: %s is missing; work after start dropped it without a rule saying so (store.RegisterIndexRule)", stage, ix.Name)
			}
		}
		expected, err := store.ExpectedIndexes(d)
		if err != nil {
			t.Fatal(err)
		}
		known := map[string]bool{}
		shapes := map[string]bool{}
		for _, ix := range expected {
			if known[ix.Name] {
				t.Fatalf("index %s has two definitions", ix.Name)
			}
			known[ix.Name] = true
			shapes[fmt.Sprint(ix.Unique, ix.Table, ix.Def)] = true
		}
		live, err := store.SchemaIndexManifest(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		for _, ix := range live {
			if !known[ix.Name] && (d == store.Postgres || !shapes[fmt.Sprint(ix.Unique, ix.Table, ix.Def)]) {
				t.Fatalf("%s: %s (%s) was built after start but is not registered (store.RegisterRuntimeIndex)", stage, ix.Name, ix.Def)
			}
		}
	}
	check("fresh")
	// The first rebuild makes catalog_rank_b live, the second catalog_rank_a.
	for _, side := range []string{"b", "a"} {
		if _, err := cat.RebuildRank(ctx); err != nil {
			t.Fatal(err)
		}
		check("rank on " + side)
		name := "catalog_rank_" + side + "_pop"
		if _, err := db.ExecContext(ctx, `DROP INDEX `+name); err != nil {
			t.Fatal(err)
		}
		missing, err := store.MissingIndexes(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(missing, func(ix store.ExpectedIndex) bool { return ix.Name == name }) {
			t.Fatalf("the live rank copy lost %s and the check did not see it: %v", name, missing)
		}
		if _, err := store.RepairMissingIndexes(ctx, db, quietLog()); err != nil {
			t.Fatal(err)
		}
		check("rank on " + side + " repaired")
	}
}

// TestIndexDropsStayInTheirComponent keeps every new index drop in the
// component that created the index (store.RegisteredIndexDrops says why).
// The drops listed here shipped before the repair existed: every node that
// repairs indexes already knows them.
func TestIndexDropsStayInTheirComponent(t *testing.T) {
	shipped := map[string]bool{}
	for _, drop := range shippedForeignIndexDrops {
		shipped[drop] = true
	}
	for _, drop := range store.RegisteredIndexDrops() {
		if len(drop.CreatedBy) == 0 || slices.Contains(drop.CreatedBy, drop.Component) {
			continue
		}
		key := fmt.Sprintf("%s/%d %s", drop.Component, drop.Version, drop.Index)
		if !shipped[key] {
			t.Errorf("%s drops an index %v created; drop it in a new version of that component", key, drop.CreatedBy)
		}
	}
}

// shippedForeignIndexDrops are "component/version index" drops of an index
// another component created, released before 0.4.2.
var shippedForeignIndexDrops = []string{
	"catalog_person_credit_order/1 catalog_person_title_rank_top", // v0.4.2-beta.7
}

// upgradedServerDatabase is a SQLite database without this release's title
// indexes that a server opened and finished upgrading, as it does after it
// listens.
func upgradedServerDatabase(t *testing.T) *sql.DB {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	old, _, err := store.OpenWith(store.WithMigrationCeiling(ctx, map[string]int{catalog.TitleIndexMigration: 1}),
		store.Options{DataDir: dir, Logger: quietLog(), DeferPlannerStats: true})
	if err != nil {
		t.Fatalf("create the database: %v", err)
	}
	if err := store.CheckpointFull(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db := openAsServer(t, dir)
	if err := store.FinishUpgradeSnapshot(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatal(err)
	}
	return db
}

func indexCount(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND tbl_name=?`, table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func sqliteIndexExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name=?`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// TestIndexRepairChecksEachIndexAgainBeforeItsBuild drops an index of the live
// popularity rank, lets a repair pass find it missing, and only then makes
// the other copy of the rank live, as a rebuild does. The pass must check again before the build and leave it dropped,
// and still rebuild the other missing indexes.
//
// On PostgreSQL another builder holds the index-build session meanwhile. The
// pass stops at once and says it is queued, never that it rebuilds. A
// release of the session by another node (store.NoteIndexBuildReleased, as
// the cluster bus delivers it) resumes the pass, whose list follows the
// live schema; the holder's own release starts the pass that finishes the
// work (store.OnIndexBuildReleased), with no wait and no timer.
func TestIndexRepairChecksEachIndexAgainBeforeItsBuild(t *testing.T) {
	// No wall-clock budget: building the database and its indexes takes as
	// long as the machine needs. Each wait below ends on its event; a real
	// hang still ends at the go test -timeout, with every goroutine's stack.
	ctx := t.Context()
	db, err := store.OpenMemoryOwnDatabase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const replaced = "catalog_rank_a_pop"
	for _, name := range []string{replaced, sampleIndex.name} {
		if _, err := db.ExecContext(ctx, `DROP INDEX `+name); err != nil {
			t.Fatal(err)
		}
	}
	swap := func() {
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES('rank_side','b') ON CONFLICT(k) DO UPDATE SET v=excluded.v`); err != nil {
			t.Fatal(err)
		}
	}
	if store.DialectOf(db) == store.Postgres {
		passes := make(chan error, 4)
		store.OnIndexBuildReleased(db, func(resume bool) {
			if resume {
				_, err := store.ResumeIndexRepair(ctx, db, quietLog())
				passes <- err
			}
		})
		defer store.OnIndexBuildReleased(db, nil)
		held, release := make(chan struct{}), make(chan struct{})
		released := false
		defer func() {
			if !released {
				close(release)
			}
		}()
		holder := make(chan error, 1)
		go func() {
			_, err := store.TryPostgresIndexBuild(ctx, db, func(*sql.Conn) error {
				close(held)
				<-release
				return nil
			})
			holder <- err
		}()
		<-held
		// The session is taken: the pass returns at once, queued. A fresh
		// schema also lacks the playlist lookup its leader builds after
		// start.
		if n, err := store.RepairMissingIndexes(ctx, db, quietLog()); err != nil || n != 3 {
			t.Fatalf("repair: %d, %v", n, err)
		}
		if status := store.IndexRepair(db); !status.Queued || status.Rebuilding != "" || len(status.Missing) != 3 {
			t.Fatalf("queued: status %+v", status)
		}
		// Another node builds one of them and releases its session: the
		// resumed pass drops it from the list, and is queued again.
		if _, err := db.ExecContext(ctx, sampleIndex.create()); err != nil {
			t.Fatal(err)
		}
		if !store.NoteIndexBuildReleased(db) {
			t.Fatal("another node's release does not resume the queued repair")
		}
		if _, err := store.ResumeIndexRepair(ctx, db, quietLog()); err != nil {
			t.Fatal(err)
		}
		if status := store.IndexRepair(db); !status.Queued || len(status.Missing) != 2 || slices.Contains(status.Missing, sampleIndex.name) {
			t.Fatalf("after another node built %s: status %+v", sampleIndex.name, status)
		}
		swap()
		close(release)
		released = true
		if err := <-holder; err != nil {
			t.Fatal(err)
		}
		// The holder's release starts the pass that finishes the work.
		select {
		case err := <-passes:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("releasing the index-build session started no repair pass")
		}
		if valid, err := store.PostgresIndexValid(ctx, db, "plugin_item_members_by_member"); err != nil || !valid {
			t.Fatalf("the pass the release started did not build plugin_item_members_by_member (%v)", err)
		}
	} else {
		if n, err := store.RepairMissingIndexes(ctx, db, quietLog()); err != nil || n != 2 {
			t.Fatalf("repair: %d, %v", n, err)
		}
		swap()
		if err := store.DrainOnlineWork(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	live, err := store.SchemaIndexManifest(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, ix := range live {
		names[ix.Name] = true
	}
	if names[replaced] {
		t.Fatalf("the repair rebuilt %s after the swap was recorded", replaced)
	}
	if !names[sampleIndex.name] {
		t.Fatal("the repair did not rebuild " + sampleIndex.name)
	}
	if status := store.IndexRepair(db); status.Pending() || status.Failed != "" || status.Rebuilding != "" || status.Queued {
		t.Fatalf("repair status %+v", status)
	}
}

// TestMissingIndexesSeesACopyUnderAnotherName checks that an index that
// exists under another name, spelled differently, is not built twice, and
// that one that differs is. PostgreSQL compares the indexes' structure, not
// pg_get_indexdef's text, which changes between versions and never matches
// the definitions components register in their own words.
func TestMissingIndexesSeesACopyUnderAnotherName(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pg := store.DialectOf(db) == store.Postgres
	reported := func(name string) bool {
		t.Helper()
		missing, err := store.MissingIndexes(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(missing, func(ix store.ExpectedIndex) bool { return ix.Name == name })
	}
	exec := func(statement string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DROP INDEX ` + sampleIndex.name)
	if pg {
		exec(sampleIndex.copyPostgres("sample_copy"))
	} else {
		exec(sampleIndex.copySQLite("sample_copy"))
	}
	if reported(sampleIndex.name) {
		t.Fatal(sampleIndex.name + " is reported missing beside a copy of it")
	}
	exec(`DROP INDEX sample_copy`)
	exec(sampleIndex.otherColumns("sample_other"))
	if !reported(sampleIndex.name) {
		t.Fatal("an index of other columns counts as " + sampleIndex.name)
	}
	if pg {
		// Registered in the component's words, not PostgreSQL's.
		if !reported("plugin_item_members_by_member") {
			t.Fatal("a fresh schema is expected to lack plugin_item_members_by_member")
		}
		exec(`CREATE INDEX members_copy ON plugin_item_members USING btree (item_ref, member_ref, "position")`)
		if reported("plugin_item_members_by_member") {
			t.Fatal("plugin_item_members_by_member is reported missing beside a copy of it")
		}
	}
}

// TestMissingIndexBuildThatFailsWaitsForTheNextCheck rebuilds a unique
// index over a table that holds duplicates: its build fails every time. The
// failure is reported as such, never as queued; on PostgreSQL the invalid
// index the failed build left is dropped (it would still refuse
// duplicates); the other missing index is rebuilt; and nothing tries the
// failed one again until the next database check, which builds it once
// the duplicates are gone.
func TestMissingIndexBuildThatFailsWaitsForTheNextCheck(t *testing.T) {
	// No wall-clock budget: building the database and its indexes takes as
	// long as the machine needs. Each wait below ends on its event; a real
	// hang still ends at the go test -timeout, with every goroutine's stack.
	ctx := t.Context()
	db, err := store.OpenMemoryOwnDatabase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pg := store.DialectOf(db) == store.Postgres
	const unique = "variants_ids_pair"
	for _, name := range []string{unique, sampleIndex.name} {
		if _, err := db.ExecContext(ctx, `DROP INDEX `+name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO variants_ids(media_id, rating_key, release_id) VALUES (1, 7, 'r'), (2, 7, 'r')`); err != nil {
		t.Fatal(err)
	}
	present := func(name string) bool {
		t.Helper()
		q := `SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name=?`
		if pg {
			q = `SELECT COUNT(*) FROM pg_class WHERE relname=? AND relnamespace=to_regnamespace(current_schema())`
		}
		var n int
		if err := db.QueryRowContext(ctx, q, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n != 0
	}
	repair := func() error {
		t.Helper()
		_, err := store.RepairMissingIndexes(ctx, db, quietLog())
		if derr := store.DrainOnlineWork(ctx, db); derr != nil {
			// SQLite: a failed build is not left on the queue to retry.
			t.Fatalf("the online work queue kept a failed build: %v", derr)
		}
		return err
	}
	err = repair()
	if pg && err == nil {
		t.Fatal("the failed build was not reported")
	}
	status := store.IndexRepair(db)
	if status.Queued || status.Rebuilding != "" || !slices.Equal(status.Missing, []string{unique}) ||
		!strings.HasPrefix(status.Failed, unique+": ") {
		t.Fatalf("after the failed build: status %+v", status)
	}
	if present(unique) {
		t.Fatalf("the failed build of %s left an index behind", unique)
	}
	if !present(sampleIndex.name) {
		t.Fatal("the failure held back the other missing index")
	}
	if pg {
		// A release of the session compares the list with the live schema
		// again (another node may have built it) and leaves the failed
		// build alone: it is still missing, still failed.
		if !store.NoteIndexBuildReleased(db) {
			t.Fatal("a release does not compare a list that names a failed index")
		}
		if n, err := store.ResumeIndexRepair(ctx, db, quietLog()); err != nil || n != 1 {
			t.Fatalf("resume: %d, %v", n, err)
		}
		if present(unique) {
			t.Fatalf("the resumed pass built %s again", unique)
		}
		if status := store.IndexRepair(db); !strings.HasPrefix(status.Failed, unique+": ") || !slices.Equal(status.Missing, []string{unique}) {
			t.Fatalf("after a release: status %+v", status)
		}
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM variants_ids WHERE media_id=2`); err != nil {
		t.Fatal(err)
	}
	if err := repair(); err != nil {
		t.Fatal(err)
	}
	if !present(unique) {
		t.Fatalf("the next check did not build %s", unique)
	}
	if status := store.IndexRepair(db); status.Pending() || status.Failed != "" || status.Queued {
		t.Fatalf("after the next check: status %+v", status)
	}
}

// TestIndexRepairBuildMeetsAnOpeningNode runs a repair build while another
// node opens the database, which takes the migration lock the build session
// holds. A node of this release asks for the lock without waiting in the
// database, so the build finishes and the open follows it: the open goes
// before the pass's next index, which stops queued behind it, and the end
// of the migration resumes the pass (the server's release hook), which
// builds it. A node of an
// older release waits for it inside a statement, whose snapshot the build
// waits for: PostgreSQL ends one of the two as a deadlock. When it ends the
// build, that is a failure of the index, never "queued" (no one else holds
// the session, so no release would ever resume it), and the invalid index
// the build left is dropped.
func TestIndexRepairBuildMeetsAnOpeningNode(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("PostgreSQL only")
	}
	name := sampleIndex.name
	run := func(t *testing.T, open func(ctx context.Context, db *sql.DB) error, olderRelease bool) {
		// No wall-clock budget: building the database and its indexes takes as
		// long as the machine needs. Each wait below ends on its event; a real
		// hang still ends at the go test -timeout, with every goroutine's stack.
		ctx := t.Context()
		db, err := store.OpenMemoryOwnDatabase(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.ExecContext(ctx, `DROP INDEX `+name); err != nil {
			t.Fatal(err)
		}
		var deadlockTimeout time.Duration
		var setting string
		if err := db.QueryRowContext(ctx, `SELECT current_setting('deadlock_timeout')`).Scan(&setting); err != nil {
			t.Fatal(err)
		}
		if deadlockTimeout, err = time.ParseDuration(setting); err != nil {
			t.Fatalf("deadlock_timeout %q: %v", setting, err)
		}
		waiting := func(query string) {
			t.Helper()
			for {
				var n int
				if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity
					WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE ?`, query).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n != 0 {
					return
				}
				select {
				case <-ctx.Done():
					t.Fatalf("nothing waits running %q", query)
				case <-time.After(10 * time.Millisecond):
				}
			}
		}
		// A writer keeps the build in its first wait while the node opens.
		w, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Rollback()
		if _, err := w.ExecContext(ctx, `LOCK TABLE `+sampleIndex.table+` IN ROW EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
		// As the server does: a release that finds the pass queued resumes
		// it (watchIndexBuildReleases).
		resumed := make(chan struct{}, 64)
		store.OnIndexBuildReleased(db, func(resume bool) {
			if resume {
				_, _ = store.ResumeIndexRepair(ctx, db, quietLog())
				resumed <- struct{}{}
			}
		})
		defer store.OnIndexBuildReleased(db, nil)
		repaired := make(chan error, 1)
		go func() { _, err := store.RepairMissingIndexes(ctx, db, quietLog()); repaired <- err }()
		waiting("CREATE INDEX CONCURRENTLY " + name + "%")
		opened := make(chan error, 1)
		go func() { opened <- open(ctx, db) }()
		if olderRelease {
			waiting("SELECT pg_advisory_xact_lock%")
		}
		// Past the opener's own deadlock check, so that if the two end up
		// waiting for each other the build is the one PostgreSQL ends.
		time.Sleep(2 * deadlockTimeout)
		select {
		case err := <-opened:
			t.Fatalf("the node opened while the build held the migration lock: %v", err)
		default:
		}
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
		repairErr := <-repaired
		openErr := <-opened
		status := store.IndexRepair(db)
		if !olderRelease && openErr == nil {
			// Queued behind the open, which went first. The open releases
			// the session at the end of its migration and after each
			// chunked migration it finishes then, each in a session of its
			// own (finishPostgresChunkMigrations), and every release
			// resumes the pass: one that lands between two of them is
			// queued again, and the next resumes it. Every pass after the
			// first is such a resume and says when it is done.
			for status.Queued || (status.Pending() && status.Failed == "") {
				select {
				case <-resumed:
				case <-ctx.Done():
					t.Fatalf("the repair says it is queued behind a build that is its own: %+v", status)
				}
				status = store.IndexRepair(db)
			}
		}
		// An older release's open says nothing when it is done: the pass
		// waits for its lock and finishes once it rolls back, whichever of
		// the two PostgreSQL ended. It never ends queued.
		if status.Queued {
			t.Fatalf("the repair says it is queued behind a build that is its own: %+v", status)
		}
		valid, err := store.PostgresIndexValid(ctx, db, name)
		if err != nil {
			t.Fatal(err)
		}
		if !olderRelease {
			if openErr != nil || repairErr != nil || !valid || status.Pending() {
				t.Fatalf("open: %v; repair: %v; %s valid: %v; status %+v", openErr, repairErr, name, valid, status)
			}
			return
		}
		if valid {
			// The opener was the one ended.
			t.Logf("PostgreSQL ended the opening node: %v", openErr)
			if openErr == nil || repairErr != nil || status.Pending() {
				t.Fatalf("open: %v; repair: %v; status %+v", openErr, repairErr, status)
			}
			return
		}
		t.Logf("PostgreSQL ended the build: %v", repairErr)
		if repairErr == nil || !slices.Equal(status.Missing, []string{name}) || !strings.HasPrefix(status.Failed, name+": ") {
			t.Fatalf("the build was ended: repair %v, status %+v", repairErr, status)
		}
		var left bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_class WHERE relname=? AND relnamespace=to_regnamespace(current_schema()))`, name).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left {
			t.Fatalf("the failed build left an invalid %s", name)
		}
	}
	t.Run("this release", func(t *testing.T) {
		run(t, store.Migrate, false)
	})
	t.Run("an older release", func(t *testing.T) {
		run(t, func(ctx context.Context, db *sql.DB) error {
			// What 0.4.1 runs when it opens the database.
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(1165256818, hashtext(current_schema()))`)
			return err
		}, true)
	})
}

// TestServerStartRepairsMissingIndexesOnSQLite runs the upgrade work a
// SQLite server does after it listens, on a database that lacks an index. The repair runs once the upgrade work
// is done and the schema is the one this release describes: it compares
// for real and rebuilds the index at that start, not at the next day's
// maintenance.
func TestServerStartRepairsMissingIndexesOnSQLite(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("SQLite only: runDeferredPostgresIndexes runs PostgreSQL's pass")
	}
	// No wall-clock budget: building the database and its indexes takes as
	// long as the machine needs. Each wait below ends on its event; a real
	// hang still ends at the go test -timeout, with every goroutine's stack.
	ctx := t.Context()
	db := upgradedServerDatabase(t)
	defer db.Close()
	if _, err := db.ExecContext(ctx, `DROP INDEX `+sampleIndex.name); err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(db, nil, config.Catalog{}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	serve, stop := context.WithCancel(ctx)
	served := make(chan struct{})
	go func() {
		defer close(served)
		store.ServeOnlineWork(serve, db, nil)
	}()
	defer func() { stop(); <-served }()
	a := &App{db: db, catalog: cat, log: quietLog(), opts: Options{DataDir: t.TempDir()}}
	work := make(chan struct{})
	go func() {
		defer close(work)
		a.runUpgradeWork(ctx)
	}()
	<-work
	waitIdle(&a.background)
	if err := store.DrainOnlineWork(ctx, db); err != nil {
		t.Fatal(err)
	}
	if !sqliteIndexExists(t, db, sampleIndex.name) {
		t.Fatalf("the start did not rebuild %s; status %+v", sampleIndex.name, store.IndexRepair(db))
	}
	if status := store.IndexRepair(db); status.Pending() || status.Failed != "" {
		t.Fatalf("status %+v", status)
	}
}

// TestIndexBuildReleaseOfAnotherNodeResumesTheRepair queues the repair
// behind a session another node holds, as this node sees it, and delivers
// that node's release on the cluster bus: the repair resumes and finishes.
// This node's own echo of the event resumes nothing a second time, and a
// release while nothing is queued starts no pass.
func TestIndexBuildReleaseOfAnotherNodeResumesTheRepair(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("PostgreSQL only")
	}
	// No wall-clock budget: building the database and its indexes takes as
	// long as the machine needs. Each wait below ends on its event; a real
	// hang still ends at the go test -timeout, with every goroutine's stack.
	ctx := t.Context()
	db, err := store.OpenMemoryOwnDatabase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	name := sampleIndex.name
	if _, err := db.ExecContext(ctx, `DROP INDEX `+name); err != nil {
		t.Fatal(err)
	}
	bus := cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "self", Name: "self"}}, nil)
	a := &App{db: db, cluster: bus, log: quietLog()}
	stop := a.watchIndexBuildReleases()
	defer stop()

	// Another node holds the session: a connection of its own takes the
	// migration lock as its index-build session does.
	other, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.ExecContext(ctx, `SELECT pg_advisory_lock(1165256818, hashtext(current_schema()))`); err != nil {
		t.Fatal(err)
	}
	if _, err := other.ExecContext(ctx, `SELECT pg_advisory_lock(CAST(? AS BIGINT))`, store.LockHash("background-index-build")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RepairMissingIndexes(ctx, db, quietLog()); err != nil {
		t.Fatal(err)
	}
	if status := store.IndexRepair(db); !status.Queued {
		t.Fatalf("not queued behind the other node: %+v", status)
	}
	if _, err := other.ExecContext(ctx, `SELECT pg_advisory_unlock_all()`); err != nil {
		t.Fatal(err)
	}
	// This node's own echo is not the other node's release.
	if err := bus.Publish(ctx, indexBuildReleasedTopic, []byte("self")); err != nil {
		t.Fatal(err)
	}
	waitIdle(&a.background)
	if status := store.IndexRepair(db); !status.Queued {
		t.Fatalf("this node's own echo resumed the repair: %+v", status)
	}
	if err := bus.Publish(ctx, indexBuildReleasedTopic, []byte("other")); err != nil {
		t.Fatal(err)
	}
	waitIdle(&a.background)
	if valid, err := store.PostgresIndexValid(ctx, db, name); err != nil || !valid {
		t.Fatalf("the other node's release did not resume the repair (%v); status %+v", err, store.IndexRepair(db))
	}
	if status := store.IndexRepair(db); status.Queued || status.Failed != "" {
		t.Fatalf("status %+v", status)
	}
}

// waitIdle returns once no work of g runs.
func waitIdle(g *appWork) {
	if idle := g.Idle(); idle != nil {
		<-idle
	}
}
