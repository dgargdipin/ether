package app

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// A stock PostgreSQL server's lock table: max_locks_per_transaction 64 for
// each of its 122 backends (max_connections 100, autovacuum_max_workers 3
// and their launcher, max_worker_processes 8, max_wal_senders 10). Every
// session of the server shares it.
const stockPostgresLockTable = 64 * (100 + 3 + 1 + 8 + 10)

// A fresh install stopped between two batches, as a crash would stop it,
// finishes on the next start, and the schema is the one a single
// transaction installs.
func TestPostgresFreshInstallResumesAfterACrashBetweenBatches(t *testing.T) {
	dsn := os.Getenv(store.TestPostgresEnv)
	if dsn == "" {
		t.Skip("ETHER_TEST_POSTGRES is not set")
	}
	ctx := context.Background()
	resumedURL, singleURL := postgresSchemaURL(t, dsn), postgresSchemaURL(t, dsn)

	crash := errors.New("crashed after the first batch")
	batches := 0
	crashing := store.WithFreshInstallProbe(ctx, &store.FreshInstallProbe{Committed: func(int) error {
		batches++
		return crash
	}})
	if db, _, err := store.OpenWith(crashing, store.Options{URL: resumedURL, Logger: quietLog()}); !errors.Is(err, crash) {
		if db != nil {
			db.Close()
		}
		t.Fatalf("the first open = %v, want it stopped after its first batch", err)
	}
	partial := openPostgresURL(t, resumedURL)
	var receipts int
	var marked bool
	if err := partial.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM schema_migrations), to_regclass('schema_fresh_install') IS NOT NULL`).Scan(&receipts, &marked); err != nil {
		t.Fatal(err)
	}
	partial.Close()
	if batches != 1 || receipts == 0 || !marked {
		t.Fatalf("after the crash: %d batches, %d migrations recorded, unfinished mark %v", batches, receipts, marked)
	}

	resumed, _, err := store.OpenWith(ctx, store.Options{URL: resumedURL, Logger: quietLog()})
	if err != nil {
		t.Fatalf("the next start: %v", err)
	}
	defer resumed.Close()
	whole := store.WithFreshInstallProbe(ctx, &store.FreshInstallProbe{BatchSteps: -1})
	single, _, err := store.OpenWith(whole, store.Options{URL: singleURL, Logger: quietLog()})
	if err != nil {
		t.Fatalf("install in one transaction: %v", err)
	}
	defer single.Close()

	var left bool
	if err := resumed.QueryRowContext(ctx, `SELECT to_regclass('schema_fresh_install') IS NOT NULL`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left {
		t.Error("the finished install left its unfinished mark, schema_fresh_install")
	}
	assertSameReceipts(t, resumed, single)
	assertSameSchema(t, postgresUpgradedSchema(t, resumed), postgresUpgradedSchema(t, single))
}

// Every batch of a fresh install holds less than half of a stock server's
// lock table, so a server shared with other applications installs Ether.
func TestPostgresFreshInstallBatchesStayInsideAStockLockTable(t *testing.T) {
	dsn := os.Getenv(store.TestPostgresEnv)
	if dsn == "" {
		t.Skip("ETHER_TEST_POSTGRES is not set")
	}
	var held []int
	ctx := store.WithFreshInstallProbe(context.Background(), &store.FreshInstallProbe{Committed: func(objects int) error {
		held = append(held, objects)
		return nil
	}})
	db, _, err := store.OpenWith(ctx, store.Options{URL: postgresSchemaURL(t, dsn), Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	t.Logf("%d batches held %v locked objects; a stock lock table has %d entries", len(held), held, stockPostgresLockTable)
	if len(held) < 2 {
		t.Fatalf("the install committed %d batches", len(held))
	}
	for i, objects := range held {
		if objects > stockPostgresLockTable/2 {
			t.Errorf("batch %d held %d locked objects, over half of a stock lock table (%d); apply fewer migrations a batch (store.freshInstallBatchSteps) or split the migration",
				i+1, objects, stockPostgresLockTable)
		}
	}
}
