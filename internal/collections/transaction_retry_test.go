package collections_test

import (
	"encoding/json"
	"log/slog"
	"os"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCollectionCreateAndSaveRetryPostgresDeadlock(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{Language: "en-US", Region: "US"}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	rebuilt := make(chan collections.RebuildEvent, 4)
	svc, err := collections.New(db, cat, slog.Default(), collections.WithOnRebuilt(func(e collections.RebuildEvent) {
		rebuilt <- e
	}))
	if err != nil {
		t.Fatal(err)
	}

	// Let the spec and its ordinary triggers run, then have PostgreSQL abort
	// the first commit for each operation. Sequences survive rollback, so the
	// database can count attempted commits independently of saved changes.
	for _, q := range []string{
		`CREATE SEQUENCE test_spec_insert_attempts`,
		`CREATE SEQUENCE test_spec_update_attempts`,
		`CREATE TABLE test_spec_changes (operation TEXT NOT NULL)`,
		`CREATE FUNCTION test_abort_spec_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			INSERT INTO test_spec_changes VALUES (TG_OP);
			IF nextval(TG_ARGV[0]::regclass) = 1 THEN
				RAISE EXCEPTION 'test deadlock' USING ERRCODE = '40P01';
			END IF;
			RETURN NULL;
		END;
		$$`,
		`CREATE CONSTRAINT TRIGGER test_abort_insert AFTER INSERT ON collections_specs
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.builtin = 0)
		EXECUTE FUNCTION test_abort_spec_commit('test_spec_insert_attempts')`,
		`CREATE CONSTRAINT TRIGGER test_abort_update AFTER UPDATE ON collections_specs
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
		WHEN (OLD.card_name_folded IS DISTINCT FROM NEW.card_name_folded)
		EXECUTE FUNCTION test_abort_spec_commit('test_spec_update_attempts')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	assertValue := func(query string, want int) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, query).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s = %d, want %d", query, got, want)
		}
	}

	spec := core.CollectionSpec{
		Name: "Original collection", MediaType: "movie", Sources: []core.CollectionSource{{Kind: "catalog"}},
		Match: "all",
		Rules: []core.CollectionRule{
			{Field: "genre", Op: "in", Value: json.RawMessage(`["Science Fiction"]`)},
			{Field: "year", Op: "gte", Value: json.RawMessage(`1980`)},
		},
	}
	created, err := svc.CreateSpec(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if created.ID != "1" || created.Name != spec.Name || created.LastBuiltAt == nil {
		t.Fatalf("unexpected created collection: %+v", created)
	}
	assertValue(`SELECT last_value FROM test_spec_insert_attempts`, 2)
	assertValue(`SELECT COUNT(*) FROM test_spec_changes WHERE operation = 'INSERT'`, 1)
	assertValue(`SELECT COUNT(*) FROM collections_specs WHERE builtin = 0`, 1)
	assertValue(`SELECT CAST(v AS INTEGER) FROM collections_meta WHERE k = 'next_id'`, 2)
	if len(rebuilt) != 1 {
		t.Errorf("create published %d rebuild events, want 1", len(rebuilt))
	}

	spec.Name = "Renamed collection"
	spec.Rules[1].Value = json.RawMessage(`1990`)
	saved, err := svc.UpdateSpec(ctx, created.ID, spec)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ID != created.ID || saved.Name != spec.Name {
		t.Fatalf("unexpected saved collection: %+v", saved)
	}
	assertValue(`SELECT last_value FROM test_spec_update_attempts`, 2)
	assertValue(`SELECT COUNT(*) FROM test_spec_changes WHERE operation = 'UPDATE'`, 1)
	assertValue(`SELECT COUNT(*) FROM collections_specs WHERE builtin = 0`, 1)
	var builds []string
	for len(rebuilt) > 0 {
		e := <-rebuilt
		builds = append(builds, e.CollectionID+":"+e.CollectionName)
	}
	if want := []string{created.ID + ":" + created.Name, saved.ID + ":" + saved.Name}; !slices.Equal(builds, want) {
		t.Errorf("rebuild events = %v, want %v", builds, want)
	}
}
