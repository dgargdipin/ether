package vault

import (
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func sparseNZBNumbered(i int) string {
	return fmt.Sprintf(`<nzb><file subject="Movie.%d.2020.1080p.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">s%da@x</segment><segment bytes="500" number="90">s%db@x</segment></segments></file></nzb>`, i, i, i)
}

// Rejected payloads use at most a tenth of the vault cap, or a fixed
// allowance without one. A server that rejects far more than that keeps the
// newest payloads; older ones keep their row and aliases as a tombstone, and
// stay invisible to Play.
func TestRejectedPayloadsKeepTheirOwnCap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rejects int
		fit     int  // rejected payloads that fit in a tenth of the cap
		capped  bool // false: no vault cap, the default allowance applies
	}{
		{"far more than the cap", 40, 3, true},
		{"under the cap", 3, 5, true},
		{"no vault cap", 40, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			lib, db := openRejectedTest(t)
			good, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "good"}, NZB: []byte(goodNZB)})
			if err != nil {
				t.Fatal(err)
			}
			keys := make([]Key, tc.rejects)
			var limit int64
			for i := range keys {
				keys[i], _ = putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: fmt.Sprint("r", i)}, NZB: []byte(sparseNZBNumbered(i))})
				if i == 0 {
					var one int64
					if err := db.QueryRowContext(ctx, `SELECT len FROM vault_releases WHERE key=?`, keys[0]).Scan(&one); err != nil {
						t.Fatal(err)
					}
					// Payloads differ by a few bytes: leave room for fit of them.
					limit = one*int64(tc.fit) + one/2
					if tc.capped {
						lib.SetCapBytes(limit * rejectedCapShare)
					} else {
						setRejectedLimits(t, limit, rejectedRowLimit)
					}
				}
				var kept int64
				if err := db.QueryRowContext(ctx, `SELECT COALESCE(sum(len),0) FROM vault_releases WHERE dead=?`, rejectedDead).Scan(&kept); err != nil {
					t.Fatal(err)
				}
				if kept > limit {
					t.Fatalf("after %d rejects: %d rejected bytes kept, limit %d", i+1, kept, limit)
				}
			}
			evicted := 0
			if tc.rejects > tc.fit {
				evicted = tc.rejects - tc.fit
			}
			for i, k := range keys {
				o, found, err := lib.OutcomeByAlias(ctx, "ix", fmt.Sprint("r", i))
				want := OutcomeRejected
				if i < evicted {
					want = OutcomeRejectedEvicted
				}
				if err != nil || !found || o.Key != k || o.State != want || o.Reason != RejectSparse {
					t.Fatalf("reject %d: outcome %+v found=%v err=%v, want state %d", i, o, found, err, want)
				}
				if _, found, err := lib.ByAlias(ctx, "ix", fmt.Sprint("r", i)); err != nil || found {
					t.Fatalf("reject %d visible by alias: found=%v err=%v", i, found, err)
				}
				var name, sortName, titleKey, info string
				var size int64
				if err := db.QueryRowContext(ctx, `SELECT name,name_sort,title_key,info,size FROM vault_releases WHERE key=?`, k).Scan(&name, &sortName, &titleKey, &info, &size); err != nil {
					t.Fatal(err)
				}
				if name != "" || sortName != "" || titleKey != "" || info != "{}" {
					t.Fatalf("reject %d stored searchable metadata: %q %q %q %q", i, name, sortName, titleKey, info)
				}
				// Even under a name, a rejected row is not found by name:
				// the lookup itself leaves rejected records out.
				if _, err := db.ExecContext(ctx, `UPDATE vault_releases SET name=? WHERE key=?`, fmt.Sprint("Rejected.", i), k); err != nil {
					t.Fatal(err)
				}
				if _, found, err := lib.ByNZBName(ctx, fmt.Sprint("Rejected.", i), size); err != nil || found {
					t.Fatalf("reject %d visible by name: found=%v err=%v", i, found, err)
				}
				_, err = lib.RejectedRecord(ctx, k)
				if (i < evicted) != (err != nil) {
					t.Fatalf("reject %d payload: %v (evicted %v)", i, err, i < evicted)
				}
			}
			if err := lib.Compact(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := lib.RejectedRecord(ctx, keys[len(keys)-1]); err != nil {
				t.Fatalf("newest rejected payload after compaction: %v", err)
			}
			if _, err := lib.Get(ctx, good); err != nil {
				t.Fatalf("playable record touched by the rejected cap: %v", err)
			}
			// The same unplayable NZB offered again stores its payload again.
			if evicted > 0 {
				if _, err := putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: "r0"}, NZB: []byte(sparseNZBNumbered(0))}); err == nil {
					t.Fatal("rejected put returned no error")
				}
				if _, err := lib.RejectedRecord(ctx, keys[0]); err != nil {
					t.Fatalf("re-offered payload: %v", err)
				}
				if o, err := lib.Outcome(ctx, keys[0]); err != nil || o.State != OutcomeRejected {
					t.Fatalf("re-offered outcome %+v %v", o, err)
				}
			}
		})
	}
}

// Rejected records keep their rows, with or without a payload, only up to a
// count; past it the oldest go, rows and aliases.
func TestRejectedTombstonesAreBounded(t *testing.T) {
	ctx := t.Context()
	lib, db := openRejectedTest(t)
	setRejectedLimits(t, rejectedDefaultBytes, 5)
	lib.SetCapBytes(rejectedCapShare * 700) // room for one rejected payload: each new one drops the one before
	for i := range 20 {
		_, _ = putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: fmt.Sprint("r", i)}, NZB: []byte(sparseNZBNumbered(i))})
		var tombstones, rows, aliases int
		if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM vault_releases WHERE dead=?),(SELECT count(*) FROM vault_releases),(SELECT count(*) FROM vault_aliases)`, rejectedEvicted).Scan(&tombstones, &rows, &aliases); err != nil {
			t.Fatal(err)
		}
		if want := min(i, 4); tombstones != want || rows != want+1 || aliases != rows {
			t.Fatalf("after %d rejects: %d tombstones, %d rows, %d aliases", i+1, tombstones, rows, aliases)
		}
	}
	// The newest tombstones remain; the oldest are gone with their aliases.
	for i, want := range map[int]OutcomeState{0: -1, 14: -1, 15: OutcomeRejectedEvicted, 18: OutcomeRejectedEvicted, 19: OutcomeRejected} {
		o, found, err := lib.OutcomeByAlias(ctx, "ix", fmt.Sprint("r", i))
		if err != nil || found != (want >= 0) || (found && o.State != want) {
			t.Fatalf("r%d: %+v found=%v err=%v, want state %d", i, o, found, err, want)
		}
	}
}

// One rejected document offered under ever new release ids keeps only the
// newest ids as aliases.
func TestRejectedAliasesAreBounded(t *testing.T) {
	ctx := t.Context()
	lib, db := openRejectedTest(t)
	for i := range rejectedAliasLimit + 20 {
		_, _ = putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: fmt.Sprintf("id-%03d", i)}, NZB: []byte(sparseNZB)})
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM vault_aliases`).Scan(&n); err != nil || n > rejectedAliasLimit {
			t.Fatalf("after %d ids: %d aliases (%v), bound %d", i+1, n, err, rejectedAliasLimit)
		}
	}
	for i, want := range map[int]bool{0: false, 19: false, 20: true, rejectedAliasLimit + 19: true} {
		if _, found, _ := lib.OutcomeByAlias(ctx, "ix", fmt.Sprintf("id-%03d", i)); found != want {
			t.Fatalf("id-%03d known = %v, want %v", i, found, want)
		}
	}
}

// A rejected document larger than the whole rejected budget keeps only its
// tombstone.
func TestRejectedDocumentOverTheBudgetKeepsItsTombstoneOnly(t *testing.T) {
	ctx := t.Context()
	lib, db := openRejectedTest(t)
	lib.SetCapBytes(rejectedCapShare * 10) // ten bytes for rejected payloads
	k, _ := putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: "big"}, NZB: []byte(sparseNZB)})
	var dead int
	var held int64
	if err := db.QueryRowContext(ctx, `SELECT dead,len FROM vault_releases WHERE key=?`, k).Scan(&dead, &held); err != nil || dead != rejectedEvicted || held != 0 {
		t.Fatalf("state %d, payload %d bytes (%v), want a tombstone only", dead, held, err)
	}
	if o, found, err := lib.OutcomeByAlias(ctx, "ix", "big"); err != nil || !found || o.State != OutcomeRejectedEvicted || o.Reason != RejectSparse {
		t.Fatalf("outcome %+v %v %v", o, found, err)
	}
}

// Aliases named on a playable record after the fact keep their newest 64;
// the aliases its store wrote are never trimmed.
func TestAddedAliasesAreBounded(t *testing.T) {
	ctx := t.Context()
	lib, db := openRejectedTest(t)
	k, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "stored"}, NZB: []byte(goodNZB), Aliases: []string{"stored-link"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range rejectedAliasLimit + 10 {
		if err := lib.AddAliases(ctx, k, []Alias{{Indexer: "ix", ID: fmt.Sprintf("new-%03d", i)}}); err != nil {
			t.Fatal(err)
		}
	}
	var added, stored int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM vault_aliases WHERE key=? AND added>0),(SELECT count(*) FROM vault_aliases WHERE key=? AND added=0)`, k, k).Scan(&added, &stored); err != nil {
		t.Fatal(err)
	}
	if added != rejectedAliasLimit || stored != 2 {
		t.Fatalf("added aliases %d (want %d), stored aliases %d (want 2)", added, rejectedAliasLimit, stored)
	}
	for id, want := range map[string]bool{"new-000": false, "new-009": false, "new-010": true, "stored": true, "stored-link": true} {
		if got, found, _ := lib.ByAlias(ctx, "ix", id); found != want || (found && got != k) {
			t.Fatalf("%s: found %v, want %v", id, found, want)
		}
	}
}

// An alias that an ordinary store takes over from a learned one becomes an
// ordinary alias: never trimmed, however many aliases its new record learns.
func TestTakenOverAliasIsNotTrimmed(t *testing.T) {
	ctx := t.Context()
	lib, db := openRejectedTest(t)
	first, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "first"}, NZB: []byte(goodNZB)})
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.AddAliases(ctx, first, []Alias{{Indexer: "ix", ID: "shared"}}); err != nil {
		t.Fatal(err)
	}
	other := strings.ReplaceAll(goodNZB, "g1@x", "o1@x")
	second, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "shared"}, NZB: []byte(other)})
	if err != nil || second == first {
		t.Fatalf("second store %q %v", second, err)
	}
	var added int64
	if err := db.QueryRowContext(ctx, `SELECT added FROM vault_aliases WHERE indexer_id='ix' AND release_id='shared'`).Scan(&added); err != nil || added != 0 {
		t.Fatalf("taken-over alias added=%d (%v), want 0", added, err)
	}
	for i := range rejectedAliasLimit + 2 {
		if err := lib.AddAliases(ctx, second, []Alias{{Indexer: "ix", ID: fmt.Sprintf("learned-%03d", i)}}); err != nil {
			t.Fatal(err)
		}
	}
	if got, found, err := lib.ByAlias(ctx, "ix", "shared"); err != nil || !found || got != second {
		t.Fatalf("taken-over alias after learning: %q %v %v", got, found, err)
	}
}
