package vault

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Learned aliases name only a live record: a key that is absent, removed,
// evicted or rejected (with or without its payload) gains none, and an alias
// already naming a record keeps it. The state is read when the write runs,
// so a record evicted after the write was queued gains none either. The
// same holds through the cluster wrapper.
func TestAddAliasesNamesOnlyLiveRecords(t *testing.T) {
	for _, clustered := range []bool{false, true} {
		for _, tc := range []struct {
			name  string
			state int // dead column; -1 = no such key
			want  bool
		}{
			{"absent", -1, false},
			{"live", 0, true},
			{"removed", 1, false},
			{"evicted", quotaEvicted, false},
			{"rejected", rejectedDead, false},
			{"rejected without payload", rejectedEvicted, false},
		} {
			t.Run(fmt.Sprintf("clustered=%v/%s", clustered, tc.name), func(t *testing.T) {
				ctx := t.Context()
				lib, db := openRejectedTest(t)
				var learner AliasOutcomes = lib
				if clustered {
					wrapped, closeCluster := WithCluster(ctx, lib, nil, nil, nil)
					t.Cleanup(closeCluster)
					learner = wrapped.(AliasOutcomes)
				}
				other, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "taken"}, NZB: []byte(otherGoodNZB)})
				if err != nil {
					t.Fatal(err)
				}
				k := Key("nzb:absent")
				if tc.state >= 0 {
					if k, err = lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "stored"}, NZB: []byte(goodNZB)}); err != nil {
						t.Fatal(err)
					}
					if _, err := db.ExecContext(ctx, `UPDATE vault_releases SET dead=? WHERE key=?`, tc.state, k); err != nil {
						t.Fatal(err)
					}
				}
				if err := learner.AddAliases(ctx, k, []Alias{{Indexer: "ix", ID: "learned"}, {Indexer: "ix", ID: "taken"}}); err != nil {
					t.Fatal(err)
				}
				var learned int
				var taken Key
				if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM vault_aliases WHERE release_id='learned' AND key=?),(SELECT key FROM vault_aliases WHERE release_id='taken')`, k).Scan(&learned, &taken); err != nil {
					t.Fatal(err)
				}
				if (learned == 1) != tc.want || taken != other {
					t.Fatalf("learned alias on %s: %d (want %v); taken alias names %q, want %q", tc.name, learned, tc.want, taken, other)
				}
			})
		}
	}
}

// Learning aliases is background work under the vault writer: on SQLite it
// waits for background admission; on PostgreSQL it waits for the vault's
// pack lock, as every other alias writer does.
func TestAddAliasesWaitsLikeOtherVaultWriters(t *testing.T) {
	ctx := t.Context()
	pg := os.Getenv(store.TestPostgresEnv) != ""
	var db *sql.DB
	if pg {
		db = store.OpenTest(t)
	} else {
		var err error
		if db, err = store.Open(ctx, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
	}
	libStore, err := Open(ctx, Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	lib := libStore.(*library)
	k, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "stored"}, NZB: []byte(goodNZB)})
	if err != nil {
		t.Fatal(err)
	}
	var release func()
	var waiting func() bool
	callCtx, stats := store.WithQueryStats(ctx)
	if pg {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.LockKey(ctx, store.Postgres, tx, "vault:packs"); err != nil {
			t.Fatal(err)
		}
		release = func() { _ = tx.Commit() }
		waiting = func() bool {
			var n int
			_ = db.QueryRowContext(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted
				AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`).Scan(&n)
			return n > 0
		}
	} else {
		var held []func()
		for range 2 {
			r, err := store.BackgroundWrite(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, r)
		}
		release = func() {
			for _, r := range held {
				r()
			}
		}
		waiting = func() bool { return stats.WaitTimes().BackgroundAdmission > 0 }
	}
	released := false
	t.Cleanup(func() {
		if !released {
			release()
		}
	})
	done := make(chan error, 1)
	go func() { done <- lib.AddAliases(callCtx, k, []Alias{{Indexer: "ix", ID: "learned"}}) }()
	for !waiting() {
		select {
		case err := <-done:
			t.Fatalf("aliases written without waiting for the vault's writers: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	released = true
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, found, err := lib.ByAlias(context.Background(), "ix", "learned"); err != nil || !found || got != k {
		t.Fatalf("learned alias %q %v %v", got, found, err)
	}
}
