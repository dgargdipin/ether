package vault

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/store"
)

func putKeepingRejected(ctx context.Context, lib Store, req PutRequest) (Key, error) {
	req.KeepRejected = true
	return lib.Put(ctx, req)
}

func openRejectedTest(t *testing.T) (*library, *sql.DB) {
	t.Helper()
	db := store.OpenTest(t)
	now := time.Unix(1_800_000_000, 0)
	lib, err := Open(t.Context(), Options{Dir: t.TempDir(), DB: db, Now: func() time.Time { now = now.Add(time.Second); return now }})
	if err != nil {
		t.Fatal(err)
	}
	return lib.(*library), db
}

func TestUnplayableNZBIsKeptAsRejected(t *testing.T) {
	for _, tc := range []struct {
		name, body, reason string
		cause              error
		files              int
	}{
		{"sparse", sparseNZB, RejectSparse, nzb.ErrTooManyMissingPieces, 1},
		{"executable", executableNZB, RejectExecutable, core.ErrNotMediaFile, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			lib, _ := openRejectedTest(t)
			req := PutRequest{Release: core.Release{IndexerID: "ix", ID: "r1", Name: "Movie.2020.1080p"}, Source: "ix", NZB: []byte(tc.body)}
			_, plainErr := lib.Put(ctx, req)
			key, err := putKeepingRejected(ctx, lib, req)
			var rejected *RejectedError
			if !errors.As(err, &rejected) || rejected.Key != key || rejected.Reason != tc.reason {
				t.Fatalf("put: key=%q err=%v, want a rejected error with the key and reason %q", key, err, tc.reason)
			}
			if !errors.Is(err, tc.cause) || err.Error() != plainErr.Error() {
				t.Fatalf("put error %q must read like the refused put %q", err, plainErr)
			}
			if !strings.HasPrefix(string(key), RejectedKeyPrefix+tc.reason+":"+nzb.ContentIDPrefix) {
				t.Fatalf("key %q is not in the rejected namespace", key)
			}
			o, err := lib.Outcome(ctx, key)
			if err != nil || o.State != OutcomeRejected || o.Reason != tc.reason || o.Scope != "" || o.Key != key {
				t.Fatalf("outcome %+v, %v", o, err)
			}
			byAlias, found, err := lib.OutcomeByAlias(ctx, "ix", "r1")
			if err != nil || !found || byAlias != o {
				t.Fatalf("outcome by alias %+v found=%v err=%v, want %+v", byAlias, found, err, o)
			}
			rec, err := lib.RejectedRecord(ctx, key)
			if err != nil || len(rec.NZB.Files) != tc.files || len(rec.XML) == 0 || Key(RejectedKeyPrefix+tc.reason+":"+rec.NZB.ContentID()) != key {
				t.Fatalf("stored payload: %+v, %v", rec, err)
			}
			// The payload is the document as listed, not a playable subset.
			if _, err := lib.Get(ctx, key); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get served a rejected record: %v", err)
			}
		})
	}
}

func TestRejectedPutKeepsFirstAliasesAndStoresOnce(t *testing.T) {
	ctx := t.Context()
	lib, db := openRejectedTest(t)
	good, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "g1"}, NZB: []byte(goodNZB)})
	if err != nil {
		t.Fatal(err)
	}
	// The indexer now serves a sparse file under the same release ID, and a
	// second indexer has the same sparse post.
	first, _ := putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: "g1"}, NZB: []byte(sparseNZB)})
	second, _ := putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix2", ID: "s2"}, NZB: []byte(sparseNZB)})
	if first == "" || first != second {
		t.Fatalf("rejected keys %q and %q, want one record", first, second)
	}
	if key, found, err := lib.ByAlias(ctx, "ix", "g1"); err != nil || !found || key != good {
		t.Fatalf("alias repointed: %q %v %v", key, found, err)
	}
	if o, found, err := lib.OutcomeByAlias(ctx, "ix2", "s2"); err != nil || !found || o.Key != first {
		t.Fatalf("second indexer alias: %+v %v %v", o, found, err)
	}
	var frames int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM vault_releases WHERE key=?`, first).Scan(&frames); err != nil || frames != 1 {
		t.Fatalf("rows %d, %v", frames, err)
	}
}

func TestRejectedPayloadOutlivesEvictionAndCompaction(t *testing.T) {
	ctx := t.Context()
	lib, db := openRejectedTest(t)
	rejected, _ := putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: "s1"}, NZB: []byte(sparseNZB)})
	older, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "g1"}, NZB: []byte(goodNZB)})
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.MarkHealth(ctx, older, HealthIncomplete); err != nil {
		t.Fatal(err)
	}
	newer, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "g2"}, NZB: []byte(otherGoodNZB)})
	if err != nil {
		t.Fatal(err)
	}
	var limit int64
	if err := db.QueryRowContext(ctx, `SELECT len FROM vault_releases WHERE key=?`, newer).Scan(&limit); err != nil {
		t.Fatal(err)
	}
	lib.SetCapBytes(limit)
	if err := lib.write(ctx, func(tx *sql.Tx) error { return lib.evict(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
	// Compact under no cap: the rejected payload is within its default
	// allowance (a tenth of this tiny cap would drop it, which
	// TestCompactEnforcesRejectedRetention covers).
	lib.SetCapBytes(0)
	if err := lib.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	// The evicted record keeps its row, aliases and health: a tombstone.
	o, found, err := lib.OutcomeByAlias(ctx, "ix", "g1")
	if err != nil || !found || o.Key != older || o.State != OutcomeEvicted || o.Health != HealthIncomplete {
		t.Fatalf("evicted outcome %+v found=%v err=%v", o, found, err)
	}
	if _, err := lib.Get(ctx, older); !errors.Is(err, ErrNotFound) {
		t.Fatalf("evicted record still served: %v", err)
	}
	// The rejected payload is within its allowance and survives compaction.
	if rec, err := lib.RejectedRecord(ctx, rejected); err != nil || len(rec.XML) == 0 {
		t.Fatalf("rejected payload after compaction: %v", err)
	}
	if _, err := lib.Get(ctx, newer); err != nil {
		t.Fatalf("retained record: %v", err)
	}
	if _, found, err := lib.OutcomeByAlias(ctx, "ix", "never"); err != nil || found {
		t.Fatalf("unknown alias found=%v err=%v", found, err)
	}
	if _, err := lib.Outcome(ctx, "nzb:unknown"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
}

func TestRejectedPutStoresNothingForNonNZBBodies(t *testing.T) {
	ctx := t.Context()
	lib, db := openRejectedTest(t)
	for i, body := range []string{errorPage, `{"error":"Invalid API key"}`, `<nzb></nzb>`, ""} {
		key, err := putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: string(rune('a' + i))}, NZB: []byte(body)})
		var rejected *RejectedError
		if key != "" || err == nil || errors.As(err, &rejected) {
			t.Fatalf("body %q: key=%q err=%v", body, key, err)
		}
	}
	var rows, aliases int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM vault_releases),(SELECT count(*) FROM vault_aliases)`).Scan(&rows, &aliases); err != nil || rows+aliases != 0 {
		t.Fatalf("rows=%d aliases=%d err=%v", rows, aliases, err)
	}
}

// A database from before rejected records gains the outcome columns with
// empty values and its rows read as before.
func TestOutcomeColumnsUpgradeExistingVault(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	lib, err := Open(ctx, Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	key, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "g1"}, NZB: []byte(goodNZB)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE vault_releases DROP COLUMN outcome_scope`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE vault_releases DROP COLUMN outcome_reason`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component='vault' AND version=21`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	o, err := lib.(OutcomeReader).Outcome(ctx, key)
	if err != nil || o.State != OutcomeLive || o.Reason != "" || o.Scope != "" {
		t.Fatalf("upgraded outcome %+v, %v", o, err)
	}
	if k, found, err := lib.ByAlias(ctx, "ix", "g1"); err != nil || !found || k != key {
		t.Fatalf("upgraded alias %q %v %v", k, found, err)
	}
	if _, err := lib.Get(ctx, key); err != nil {
		t.Fatal(err)
	}
}
