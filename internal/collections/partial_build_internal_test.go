package collections

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPartialFirstBuildRetriesOnScheduleAndKeepsFullBuild(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	var clock atomic.Int64
	clock.Store(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).Unix())
	now := func() time.Time { return time.Unix(clock.Load(), 0).UTC() }
	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(now))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	first := seedTestShow(t, cat, 201, "First show", now().AddDate(0, 0, -5))
	second := seedTestShow(t, cat, 202, "Second show", now().AddDate(0, 0, -3))
	svc, err := New(db, cat, nil, WithNow(now))
	if err != nil {
		t.Fatal(err)
	}
	kind := &scriptedPluginListKind{id: "plugin:test/partial", label: "Partial feed", partial: true, titles: []core.Title{first}}
	if err := svc.RegisterSourceKind(kind); err != nil {
		t.Fatal(err)
	}
	created, err := svc.CreateSpecDeferred(ctx, core.CollectionSpec{
		Name: "Weekly picks", MediaType: MediaShow, Refresh: RefreshWeekly,
		Sources: []core.CollectionSource{{Kind: kind.ID()}}, BrowseInApps: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	unbuilt, err := svc.rowByID(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertStored := func(partial bool, count int) *specRow {
		t.Helper()
		row, err := svc.rowByID(ctx, created.ID)
		if err != nil {
			t.Fatal(err)
		}
		members, _, err := svc.loadMembers(ctx, row.id)
		if err != nil || row.lastBuilt.IsZero() || row.partialBuild != partial || len(members) != count || row.itemCount != count {
			t.Fatalf("partial = %v, last built = %v, members = %v, count = %d, err = %v",
				row.partialBuild, row.lastBuilt, members, row.itemCount, err)
		}
		return row
	}
	if got := svc.runDue(ctx, false, 0); got != 1 {
		t.Fatalf("first scheduler pass built %d collections, want 1", got)
	}
	assertStored(true, 1)
	kind.mu.Lock()
	kind.partial = false
	kind.titles = []core.Title{first, second}
	kind.mu.Unlock()
	if got := svc.runDue(ctx, false, 0); got != 0 {
		t.Fatalf("scheduler skipped backoff and built %d collections", got)
	}
	clock.Add(int64(svc.tick / time.Second))
	if got := svc.runDue(ctx, false, 0); got != 1 {
		t.Fatalf("scheduler pass after backoff built %d collections, want 1", got)
	}
	full := assertStored(false, 2)

	kind.mu.Lock()
	kind.partial = true
	kind.titles = []core.Title{first}
	kind.mu.Unlock()
	var partialErr *partialListError
	if _, err := svc.build(ctx, full); !errors.As(err, &partialErr) {
		t.Fatalf("partial refresh of full build = %v, want partial list error", err)
	}
	// Simulate a node that read the spec before the full build committed.
	if _, err := svc.build(ctx, unbuilt); !errors.Is(err, errIncompleteBuild) {
		t.Fatalf("stale first build = %v, want incomplete build rejection", err)
	}
	assertStored(false, 2)
}

func TestPurgeLocksSpecsBeforeDeletingMembers(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	svc, err := New(db, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	statements := []string{`
		CREATE TRIGGER check_collection_purge_order BEFORE DELETE ON collections_members
		WHEN EXISTS (SELECT 1 FROM collections_specs WHERE id=OLD.spec_id)
		BEGIN SELECT RAISE(ABORT,'purge must delete the spec first'); END;`}
	if store.DialectOf(db) == store.Postgres {
		statements = []string{`
			CREATE FUNCTION check_collection_purge_order() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF EXISTS (SELECT 1 FROM collections_specs WHERE id=OLD.spec_id) THEN
					RAISE EXCEPTION 'purge must delete the spec first';
				END IF;
				RETURN OLD;
			END $$;`, `
			CREATE TRIGGER check_collection_purge_order BEFORE DELETE ON collections_members
			FOR EACH ROW EXECUTE FUNCTION check_collection_purge_order();`}
	}
	for _, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	const id = 100
	if _, err := db.ExecContext(ctx, `INSERT INTO collections_specs(id,spec_json) VALUES(?,?)`, id, "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key) VALUES(?,?,?)`, id, 0, int64(core.MovieKey(1))); err != nil {
		t.Fatal(err)
	}
	if err := svc.purgeSpecs(ctx, "id=?", id); err != nil {
		t.Fatal(err)
	}
	var members int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM collections_members WHERE spec_id=?`, id).Scan(&members); err != nil || members != 0 {
		t.Fatalf("purged members remaining = %d, err = %v", members, err)
	}
	_, revision, err := svc.CollectionTabState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.purgeSpecs(ctx, "id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, after, err := svc.CollectionTabState(ctx); err != nil || after != revision {
		t.Fatalf("no-op purge changed tab revision from %s to %s, err = %v", revision, after, err)
	}
}
