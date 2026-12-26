package vault

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A sparse document and an executable one with the same message ids are two
// rejected records, each with its own reason.
func TestRejectedReasonIsPartOfItsIdentity(t *testing.T) {
	const sparseSameArticles = `<nzb><file subject="Movie.2020.1080p.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">e1@x</segment><segment bytes="500" number="90">e2@x</segment></segments></file></nzb>`
	for _, order := range [][2]string{{"sparse", "executable"}, {"executable", "sparse"}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			ctx := t.Context()
			lib, _ := openRejectedTest(t)
			body := map[string]string{"sparse": sparseSameArticles, "executable": executableNZB}
			for _, reason := range order {
				_, _ = putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: reason}, NZB: []byte(body[reason])})
			}
			for _, reason := range order {
				o, found, err := lib.OutcomeByAlias(ctx, "ix", reason)
				if err != nil || !found || o.State != OutcomeRejected || o.Reason != reason {
					t.Fatalf("%s: outcome %+v found=%v err=%v", reason, o, found, err)
				}
				rec, err := lib.RejectedRecord(ctx, o.Key)
				if err != nil || (reason == "executable") != rec.NZB.HasExecutablePayload() {
					t.Fatalf("%s: payload %v", reason, err)
				}
			}
		})
	}
}

// An older version reading the same database never takes a rejected row for
// a stored release: its alias and name lookups skip them (the statements
// below are the previous release's, verbatim).
func TestOlderVersionsIgnoreRejectedRows(t *testing.T) {
	ctx := t.Context()
	lib, db := openRejectedTest(t)
	lib.SetCapBytes(rejectedCapShare * 700) // room for one rejected payload: the second put drops the first (state 4)
	k1, _ := putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: "s1", Name: "Movie.2020.1080p", Size: 1000}, NZB: []byte(sparseNZB)})
	k2, _ := putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: "e1", Name: "Movie.2020.1080p.exe", Size: 1000}, NZB: []byte(executableNZB)})
	var states int
	if err := db.QueryRowContext(ctx, `SELECT count(DISTINCT dead) FROM vault_releases WHERE key IN (?,?)`, k1, k2).Scan(&states); err != nil || states != 2 {
		t.Fatalf("want one rejected and one dropped row: %d %v", states, err)
	}
	for _, id := range []string{"s1", "e1"} {
		var k string
		err := db.QueryRowContext(ctx, `SELECT a.key FROM vault_aliases a JOIN vault_releases r ON a.key=r.key WHERE a.indexer_id=? AND a.release_id=? AND (r.dead=0 OR (r.kind='usenet' AND r.dead<>?))`, "ix", id, 2).Scan(&k)
		if err == nil {
			t.Fatalf("older alias lookup takes rejected row %s for %s", k, id)
		}
	}
	for _, name := range []string{"Movie.2020.1080p", "Movie.2020.1080p.exe"} {
		var key string
		var matches int
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(min(key),''),count(*) FROM
		(SELECT key FROM vault_releases WHERE kind='usenet' AND dead<>? AND name=? AND size=? LIMIT 2) matches`, 2, name, 1000).Scan(&key, &matches); err != nil || matches != 0 {
			t.Fatalf("older name lookup takes %q for %s: %v", key, name, err)
		}
	}
}
