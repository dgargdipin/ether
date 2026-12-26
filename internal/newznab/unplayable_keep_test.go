package newznab

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/vault"
)

// Every indexer download of an unplayable NZB is kept in the vault as a
// rejected record under the release's alias, on every write path.
func TestIndexerGrabKeepsUnplayableNZB(t *testing.T) {
	for _, body := range []struct{ xml, reason string }{
		{unplayableSparseNZB, vault.RejectSparse},
		{unplayableExecutableNZB, vault.RejectExecutable},
	} {
		for _, path := range []string{"direct", "sync", "queued"} {
			t.Run(body.reason+" "+path, func(t *testing.T) {
				_, lib := runUnplayableFetches(t, body.xml, path)
				o, found, err := lib.(vault.OutcomeReader).OutcomeByAlias(t.Context(), "idx1", "r1")
				if err != nil || !found || o.State != vault.OutcomeRejected || o.Reason != body.reason {
					t.Fatalf("outcome %+v found=%v err=%v", o, found, err)
				}
				if rec, err := lib.(vault.OutcomeReader).RejectedRecord(t.Context(), o.Key); err != nil || len(rec.XML) == 0 {
					t.Fatalf("stored payload: %v", err)
				}
			})
		}
	}
}
