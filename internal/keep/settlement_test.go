package keep

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Backoff starts at 30 s and doubles at each step until 30 min; each step
// waits between three and five quarters of its base, never outside 30 s and
// 30 min, and jitter picks the point between them.
func TestBackoffTable(t *testing.T) {
	s := time.Second
	for _, tc := range []struct {
		elapsed   time.Duration
		low, high time.Duration
	}{
		{0, 30 * s, 37500 * time.Millisecond},
		{29999 * time.Millisecond, 30 * s, 37500 * time.Millisecond},
		{30 * s, 45 * s, 75 * s},
		{89999 * time.Millisecond, 45 * s, 75 * s},
		{90 * s, 90 * s, 150 * s},
		{210 * s, 180 * s, 300 * s},
		{450 * s, 360 * s, 600 * s},
		{930 * s, 720 * s, 1200 * s},
		{1889 * s, 720 * s, 1200 * s},
		{1890 * s, 1440 * s, 1800 * s},
		{3 * time.Hour, 1440 * s, 1800 * s},
	} {
		if got := Backoff(tc.elapsed, 0); got != tc.low {
			t.Errorf("Backoff(%v, 0) = %v, want %v", tc.elapsed, got, tc.low)
		}
		if got := Backoff(tc.elapsed, 1); got != tc.high {
			t.Errorf("Backoff(%v, 1) = %v, want %v", tc.elapsed, got, tc.high)
		}
	}
	if DownloadRecheck != 5*time.Minute {
		t.Fatal(DownloadRecheck)
	}
}

// A legacy publication of an add (Publish with OriginAdded) charges the
// job once: adds and tried up by one, an "added" attempt, and exactly one
// new revision. Settlement must leave this path as it is.
func TestLegacyPublishUnchanged(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	check(t, s.Publish(ctx, j, Hold{Protocol: "torrent", ContentKey: hashA, ReleaseID: "rel"},
		Route{ProviderID: "p", AccountFP: "a", ItemID: "1", Status: RoutePresent, Origin: OriginAdded}, Binding{BoundBy: BoundByAdd}))
	got := must(s.Job(ctx, j.ID))
	if got.Revision != j.Revision+1 || got.Adds != 1 || got.Tried != 1 || len(got.Attempts) != 1 || got.Attempts[0] != (Attempt{ReleaseID: "rel", Outcome: "added"}) {
		t.Fatalf("job %+v", got)
	}
	if b := must(s.Bindings(ctx, k.ID))[0]; b.HoldID == 0 || b.BoundBy != BoundByAdd {
		t.Fatalf("binding %+v", b)
	}
}
