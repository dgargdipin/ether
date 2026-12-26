package personalize

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestViewerStatsWakeKeepsSnapshotReadSeparate(t *testing.T) {
	h := newHarness(t, nil)
	// Drive the same coalesced wake as the scheduler without scheduling a
	// timer or relying on a race between the read and publication.
	opts := h.e.opts
	opts.RefreshEvery = time.Hour
	opts.Users = &fakeUsers{users: []core.User{{ID: 7}}}
	e := &Engine{opts: opts, log: h.e.log, store: h.e.store, state: h.st, catalog: h.cat,
		loc: time.UTC, viewerStatsWake: make(chan struct{}, 1)}
	census := store.StartCensus()
	defer census.Stop()
	read := func() {
		t.Helper()
		ctx, stats := store.WithQueryStats(perftrace.WithOrigin(t.Context(), "viewer list"))
		rows, err := e.ViewerStats(ctx, []int64{7})
		if err != nil || rows[7].UserID != 7 || stats.Queries() != 1 || stats.Writes() != 0 {
			t.Fatalf("snapshot read: rows=%v queries=%v err=%v", rows, stats.Statements(), err)
		}
	}
	read()
	read()
	select {
	case <-e.viewerStatsWake:
		e.refreshViewerStatsIfNeeded(t.Context())
	default:
		t.Fatal("missing cold wake")
	}
	read()
	if len(e.viewerStatsWake) != 0 {
		t.Fatal("published statistics still request a refresh")
	}
	for _, origin := range census.Origins() {
		if origin.Origin == "personalize viewer statistics" && !origin.Unattributed &&
			origin.Reads > 1 && origin.Writes > 0 {
			return
		}
	}
	t.Fatalf("missing scheduler read and publication: %+v", census.Origins())
}

func TestPersonalizationWritersKeepSeparateOrigins(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	census := store.StartCensus()
	defer census.Stop()
	key := movieKey(1, 3)
	logServeAt(h, 1, testNow, "home.top10", "home", key)
	h.flushServes()
	queue := func() {
		h.e.rec.record(impression{userID: 1, app: "plex", at: testNow, rows: []servedRow{
			{hubID: "home.top10", kind: KindTop10, keys: []core.RatingKey{key}},
		}})
	}
	queue()
	h.e.ObserveDeliveredPlay("worker-test", 1, key, "stremio", testNow.Add(time.Minute))
	h.e.syncEvents(ctx)
	for _, want := range []string{"personalize impressions", "personalize serve log", "personalize playback events"} {
		found := false
		for _, origin := range census.Origins() {
			if origin.Origin == want && !origin.Unattributed && origin.Writes > 0 {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing writes for %s: %+v", want, census.Origins())
		}
	}
	// Synchronous flushes are different: the caller waits for these writes.
	queue()
	request, stats := store.WithQueryStats(ctx)
	h.e.Flush(request)
	if stats.Writes() == 0 {
		t.Fatal("waiting request lost its impression writes")
	}
}
