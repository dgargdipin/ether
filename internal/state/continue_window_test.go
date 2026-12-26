package state

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestContinueSuccessorsBeforeIncludesClearedAllocatedProgress(t *testing.T) {
	s, now := newTestState(t)
	episode, _ := core.AllocatedKey(core.KindEpisode, 1)
	if err := s.ScrobbleMany(ctx, 1, []core.RatingKey{episode}); err != nil {
		t.Fatal(err)
	}
	check := func(uid int64, cutoff time.Time, accounted []core.RatingKey, want bool) {
		t.Helper()
		if got, err := s.ContinueSuccessorsBefore(ctx, uid, cutoff, accounted); err != nil || got != want {
			t.Fatalf("viewer %d cutoff %v accounted %v: got %t, %v, want %t", uid, cutoff, accounted, got, err, want)
		}
	}
	check(1, *now, nil, true)
	if err := s.UnscrobbleMany(ctx, 1, []core.RatingKey{episode}); err != nil {
		t.Fatal(err)
	}
	status, err := s.Get(ctx, 1, episode)
	if err != nil || status.ViewCount != 0 || status.ViewOffset != 0 || !status.LastViewedAt.Equal(*now) {
		t.Fatalf("expected cleared position with viewing timestamp: %+v, %v", status, err)
	}
	check(1, *now, nil, false)
	check(1, now.Add(time.Nanosecond), nil, true)
	check(1, *now, []core.RatingKey{episode}, true)
	check(2, *now, nil, true)
}
