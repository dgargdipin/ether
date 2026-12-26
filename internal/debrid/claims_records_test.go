package debrid

import (
	"context"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// A Torrin add is recorded as a creation record: a magnet answered 202 is a
// new job this add made; a 200, or a 202 from the private upload path, may
// be a job already on the account. The record never lists its job among a
// failed Play's items (they were not tracked before).
func TestTorrinCreationRecord(t *testing.T) {
	for _, tc := range []struct {
		name          string
		upload        bool
		status        int
		origin, proof string
	}{
		{"magnet, new job", false, http.StatusAccepted, originCreated, proofStrong},
		{"magnet, existing job", false, http.StatusOK, originUnknown, proofNone},
		{"private upload", true, http.StatusAccepted, originUnknown, proofNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queued := readTorrinFixture(t, "pending")
			availability := readTorrinFixture(t, "availability")
			p := torrinFixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST /api/availability":
					_, _ = w.Write(availability)
				case "POST " + torrinJobsPath, "POST " + torrinUploadPath:
					w.WriteHeader(tc.status)
					_, _ = w.Write(queued)
				case "DELETE /api/jobs/" + torrinFixtureID:
					_, _ = w.Write([]byte(`{"status":"deleted"}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			db := store.OpenTest(t)
			scope := claimTestScope(db, config.DebridTorrin, !tc.upload)
			req := AcquireRequest{InfoHash: torrinFixtureHash, CachedOnly: !tc.upload, claims: scope,
				MayRemove: func(context.Context, string) bool { return false }}
			if tc.upload {
				scope.purpose = purposeDownload
				req.torrentData = []byte("d4:infod4:name1:xee")
			}
			acq, err := p.Acquire(t.Context(), req)
			if items := scope.failedPlayItems(); len(items) != 0 {
				t.Fatalf("failed Play items %v", items)
			}
			scope.settle(acq, err)
			flushClaims(t, scope.w)
			rows := readClaims(t, db)
			if len(rows) != 1 || rows[0].itemID != torrinFixtureID || rows[0].itemKind != itemTorrent ||
				rows[0].origin != tc.origin || rows[0].proof != tc.proof {
				t.Fatalf("claims %+v", rows)
			}
		})
	}
}

// Creation records have their own room in the writer's queue: with the
// writer stalled and one place left for claims and removals, any number
// of creation records never takes it, and past their own bound they are
// dropped and counted while that place stays free.
func TestClaimExtraRecordsNeverTakeTheLastPlace(t *testing.T) {
	db := store.OpenTest(t)
	w := newClaimWriter(db, nil)
	release := stallWriter(t, w)
	for range claimQueueLimit - 1 {
		if !w.enqueue(claimOp{kind: "fill"}) {
			t.Fatal("queue full too early")
		}
	}
	before := claimDrops.get("extra")
	for range claimExtraLimit + 5 {
		w.enqueue(claimOp{kind: "extra", extra: true})
	}
	if got := claimDrops.get("extra") - before; got != 5 {
		t.Fatalf("extra drops %d, want 5", got)
	}
	ran := false
	if !w.enqueue(claimOp{kind: "removing", after: func(err error) { ran = err == nil }}) {
		t.Fatal("a creation record took the last place of a removal")
	}
	if w.enqueue(claimOp{kind: "ack"}) {
		t.Fatal("the queue took more than its bound")
	}
	release()
	flushClaims(t, w)
	w.mu.Lock()
	left, extra := len(w.queue), w.extra
	w.mu.Unlock()
	if !ran || left != 0 || extra != 0 {
		t.Fatalf("after draining: removal ran %t, queue %d, extra %d", ran, left, extra)
	}
}
