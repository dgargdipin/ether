package personalize

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/stats"
)

func TestEndedStremioPlayAppearsInViewerActivity(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	const viewerID = 2
	key := movieKey(6, 2)
	svc := stats.New(h.db, stats.Options{Now: h.clock.Now, Logger: quietLogger(), DeliveredVOD: h.e.ObserveDeliveredPlay})
	t.Cleanup(func() {
		if err := svc.Close(ctx); err != nil {
			t.Error(err)
		}
		svc.WaitForShutdown()
	})
	play := &core.PlaySession{
		ID: "stremio-play", UserID: viewerID, ClientID: "addon", Key: key,
		Client: core.ClientCaps{Protocol: "stremio"}, StartedAt: testNow.Add(-time.Minute),
		BytesServed: 2 << 20, Info: core.MediaInfo{Duration: time.Hour},
	}
	svc.ObservePlayback(playback.Event{Kind: "stop", Session: play, At: testNow})

	recent, err := h.e.RecentActivity(ctx, viewerID, 30)
	if err != nil || len(recent) != 1 || recent[0].Title.Key != key || recent[0].Completed || recent[0].Progress != 0 {
		t.Fatalf("recent activity = %+v, %v", recent, err)
	}
	if err := h.e.refreshViewerStats(ctx, true); err != nil {
		t.Fatal(err)
	}
	totals, err := h.e.ViewerStats(ctx, []int64{1, viewerID})
	if err != nil || totals[viewerID].Plays30d != 1 || totals[viewerID].HoursWatched30d != 0 || totals[1].Plays30d != 0 {
		t.Fatalf("30-day totals = %+v, %v", totals, err)
	}
	history, err := h.st.History(ctx, viewerID, time.Time{}, 10)
	if err != nil || len(history) != 0 {
		t.Fatalf("watch-state history = %+v, %v", history, err)
	}
}
