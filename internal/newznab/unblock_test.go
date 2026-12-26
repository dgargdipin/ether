package newznab

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// The owner's Unblock of a release the vault refuses as rejected makes the
// vault forget that verdict on the content: the next fetch downloads it as
// if it had never been seen (the same statements and one indexer request),
// after a restart too, and a download rejected again is refused again.
// Forgetting is content-wide: the record is keyed by the upload, so the
// same upload listed by another indexer, or reached through a release
// sharing its link, is downloaded again too.
func TestExplicitUnblockRejectedNZB(t *testing.T) {
	ok := func(grabs, queries int64) fetchStep { return fetchStep{"", true, grabs, queries} }
	fail := func(err string, grabs, queries int64) fetchStep { return fetchStep{err, false, grabs, queries} }
	runNeverTwice(t, []neverTwiceCase{
		{"executable, unblocked: downloaded again, then refused again", unplayableExecutableNZB,
			[]string{"play:idx1:g1:a", "play:idx1:g1:a", "unblock:idx1:g1", "play:idx1:g1:a", "play:idx1:g1:a", "bg:idx1:g1:a"},
			[]fetchStep{ok(1, 8), fail("not media", 1, 1), ok(2, 8), fail("not media", 2, 1), fail("not media", 2, 1)},
			[]fetchStep{fail("not media", 1, 13), fail("not media", 1, 1), fail("not media", 2, 13), fail("not media", 2, 1), fail("not media", 2, 1)}},
		{"sparse kept, unblocked", unplayableSparseNZB,
			[]string{"play:idx1:g1:a", "unblock:idx1:g1", "play:idx1:g1:a", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), ok(2, 8), ok(2, 2)},
			[]fetchStep{ok(1, 13), ok(2, 13), ok(2, 2)}},
		{"sparse dropped, unblocked", unplayableSparseNZB,
			[]string{"play:idx1:g1:a", "drop:idx1:g1", "play:idx1:g1:a", "unblock:idx1:g1", "play:idx1:g1:a", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), fail("payload missing", 1, 1), ok(2, 8), ok(2, 2)},
			[]fetchStep{ok(1, 13), fail("payload missing", 1, 1), ok(2, 13), ok(2, 2)}},
		{"executable, unblocked, then good bytes under the same id and link", unplayableExecutableNZB,
			[]string{"play:idx1:g1:a", "unblock:idx1:g1", "serve:good", "play:idx1:g1:a", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), ok(2, 8), ok(2, 2)},
			[]fetchStep{fail("not media", 1, 13), ok(2, 21), ok(2, 2)}},
		{"unblocked twice: the same as once", unplayableExecutableNZB,
			[]string{"play:idx1:g1:a", "unblock:idx1:g1", "unblock:idx1:g1", "play:idx1:g1:a", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), ok(2, 8), fail("not media", 2, 1)},
			[]fetchStep{fail("not media", 1, 13), fail("not media", 2, 13), fail("not media", 2, 1)}},
		{"unblocked, then a restart", unplayableExecutableNZB,
			[]string{"play:idx1:g1:a", "unblock:idx1:g1", "restart", "play:idx1:g1:a", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), ok(2, 8), fail("not media", 2, 1)},
			[]fetchStep{fail("not media", 1, 13), fail("not media", 2, 13), fail("not media", 2, 1)}},
		{"the same upload on two indexers: both downloaded again", unplayableExecutableNZB,
			[]string{"play:idx1:g1:a", "play:idx2:g1:a", "unblock:idx1:g1", "play:idx2:g1:a", "play:idx1:g1:a", "play:idx2:g1:a"},
			[]fetchStep{ok(1, 8), ok(2, 8), ok(3, 8), ok(4, 8), fail("not media", 4, 1)},
			[]fetchStep{fail("not media", 1, 13), fail("not media", 2, 13), fail("not media", 3, 13), fail("not media", 4, 13), fail("not media", 4, 1)}},
		{"another release on the same link: downloaded again too", unplayableExecutableNZB,
			[]string{"play:idx1:g1:a", "play:idx1:g2:a", "unblock:idx1:g1", "play:idx1:g2:a", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), fail("not media", 1, 1), ok(2, 8), fail("not media", 2, 1)},
			[]fetchStep{fail("not media", 1, 13), fail("not media", 1, 1), fail("not media", 2, 13), fail("not media", 2, 1)}},
		{"unblock of a release the vault never refused: nothing changes", playableNZB,
			[]string{"play:idx1:g1:a", "unblock:idx1:g1", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), ok(1, 2)},
			[]fetchStep{ok(1, 21), ok(1, 2)}},
	})
}

// The download after an Unblock is recorded in the download ledger like
// any other; the ledger keeps the first download's record.
func TestUnblockedDownloadIsRecordedOnce(t *testing.T) {
	for _, path := range []string{"sqlite", "pg"} {
		t.Run(path, func(t *testing.T) {
			run := newNeverTwiceRun(t, unplayableExecutableNZB, path)
			for _, op := range []string{"play:idx1:g1:a", "play:idx1:g1:a", "unblock:idx1:g1"} {
				run.do(op)
			}
			before := fetchRows(t, run.clients["idx1"])
			if len(before) != 1 {
				t.Fatalf("%d download records before the Unblock's download, want 1: %+v", len(before), before)
			}
			for _, op := range []string{"play:idx1:g1:a", "play:idx1:g1:a"} {
				run.do(op)
			}
			if rows := fetchRows(t, run.clients["idx1"]); len(rows) != 2 {
				t.Fatalf("%d download records, want 2 (the first download and the one after the Unblock): %+v", len(rows), rows)
			}
		})
	}
}

// An Unblock forgets, on the indexer the forgotten record came from, every
// cooldown group after a failed store that any identity of that record
// names (its ids, link and GUID, with the rest of each group), and the
// unblocked release id's own group on every indexer. Other releases'
// cooldowns stay.
func TestUnblockForgetsTheStoreFailureCooldown(t *testing.T) {
	run := newNeverTwiceRun(t, unplayableExecutableNZB, "sqlite")
	run.do("play:idx1:g1:a") // the rejected record, named by g1's identities on idx1
	c := run.clients["idx1"]
	until := run.now.Add(5 * time.Minute)
	rel := run.release("idx1", "g1", "a")
	sibling := run.release("idx1", "g3", "a")          // shares the link: a group the record's link alias names
	other := run.release("idx1", "g2", "b")            // unrelated
	onlyID := core.Release{ID: "bare", IndexerID: "x"} // no record: its own id is the Unblock's
	c.nzbFlightMu.Lock()
	c.nzbStoreFailures = map[string]storeFailure{}
	for _, r := range []core.Release{sibling, other} {
		ids := c.nzbIdentities(r)
		for _, id := range append(ids, "content-"+r.GUID) {
			c.nzbStoreFailures[id] = storeFailure{until: until, group: ids[0]}
		}
	}
	c.nzbFlightMu.Unlock()
	if _, err := run.manager().ForgetRejected(t.Context(), rel.ID); err != nil {
		t.Fatal(err)
	}
	c.nzbFlightMu.Lock()
	_, siblingLeft := c.nzbStoreFailures["content-g3"]
	_, otherLeft := c.nzbStoreFailures["content-g2"]
	c.nzbFlightMu.Unlock()
	if siblingLeft {
		t.Fatal("a cooldown group the forgotten record's link names was kept")
	}
	if !otherLeft {
		t.Fatal("an unrelated release's cooldown went too")
	}
	if err := c.nzbRefusal(t.Context(), other); err != vault.ErrPayloadMissing {
		t.Fatalf("the unrelated release: %v, want its cooldown", err)
	}
	c2 := run.clients["idx2"]
	c2.nzbFlightMu.Lock()
	c2.nzbStoreFailures = map[string]storeFailure{"bare": {until: until, group: "bare"}, "bare-link": {until: until, group: "bare"}}
	c2.nzbFlightMu.Unlock()
	if _, err := run.manager().ForgetRejected(t.Context(), onlyID.ID); err != nil {
		t.Fatal(err)
	}
	c2.nzbFlightMu.Lock()
	left := len(c2.nzbStoreFailures)
	c2.nzbFlightMu.Unlock()
	if left != 0 {
		t.Fatalf("%d cooldown entries of the unblocked id's group left", left)
	}
}
