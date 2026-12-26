package catalog

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresOwnerTagCounterUpgrade(t *testing.T) {
	url := os.Getenv(store.TestPostgresEnv)
	if url == "" {
		t.Skip("requires PostgreSQL transition tables")
	}
	ctx := t.Context()
	old := store.WithMigrationCeiling(ctx, map[string]int{counterKeyOrderComponent: 0})
	db, err := store.OpenTestPostgres(old, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	applied, err := store.AppliedMigrations(ctx, db)
	if err != nil || applied[franchiseKnownComponent] != 0 {
		t.Fatalf("franchise migration at counter ceiling 0 = %d (%v), want neither version applied", applied[franchiseKnownComponent], err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	check := func(t *testing.T) {
		t.Helper()
		var matches bool
		if err := db.QueryRowContext(ctx, `WITH expected AS (
 SELECT ot.tag, COUNT(*) AS n FROM catalog_owner_tags ot JOIN catalog_titles t ON t.key=ot.key GROUP BY ot.tag
), actual AS (SELECT tag,n FROM catalog_owner_tag_counts WHERE n<>0)
SELECT NOT EXISTS (
 SELECT 1 FROM expected FULL JOIN actual USING(tag) WHERE expected.n IS DISTINCT FROM actual.n
)`).Scan(&matches); err != nil || !matches {
			t.Fatalf("tag counters match the source = %v, %v", matches, err)
		}
	}
	exec(`INSERT INTO catalog_titles(key,type,title) VALUES(1,'movie','one'),(2,'movie','two'),(3,'movie','three'),(4,'movie','four')`)
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES(1,'existing'),(2,'existing')`)
	if err := store.Migrate(store.WithMigrationCeiling(ctx, map[string]int{counterKeyOrderComponent: 1}), db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	check(t)
	for _, query := range []string{
		`INSERT INTO catalog_owner_tags(key,tag) SELECT 1::BIGINT,'unused' WHERE FALSE`,
		`UPDATE catalog_owner_tags SET tag='unused' WHERE FALSE`,
		`DELETE FROM catalog_owner_tags WHERE FALSE`,
		`INSERT INTO catalog_owner_tags(key,tag) VALUES(1,'z'),(2,'a'),(3,'z'),(99,'orphan')`,
		`UPDATE catalog_owner_tags SET key=CASE WHEN key=99 THEN 1 ELSE key END, tag='moved' WHERE tag IN ('a','orphan')`,
		`UPDATE catalog_owner_tags SET key=99 WHERE key=3 AND tag='z'`,
		`DELETE FROM catalog_owner_tags WHERE tag IN ('z','existing')`,
	} {
		exec(query)
		check(t)
	}

	t.Run("title delete already holds the title", func(t *testing.T) {
		ownerTagWritesInOrder(t, db, `DELETE FROM catalog_titles WHERE key=2`,
			`INSERT INTO catalog_owner_tags(key,tag) VALUES(2,'late')`)
		check(t)
	})
	t.Run("tag insert already holds the title", func(t *testing.T) {
		ownerTagWritesInOrder(t, db, `INSERT INTO catalog_owner_tags(key,tag) VALUES(4,'early')`,
			`DELETE FROM catalog_titles WHERE key=4`)
		check(t)
	})
}

func ownerTagWritesInOrder(t *testing.T, db *sql.DB, first, second string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var pid int
	if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, first); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := db.ExecContext(ctx, second)
		done <- err
	}()
	for {
		var waiting bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE CAST(? AS INTEGER)=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("second write finished before the first committed: %v", err)
		default:
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
