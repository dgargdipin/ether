package auth

import (
	"slices"
	"testing"
	"time"
)

func TestRecentViewersAreActiveAndLatestFirst(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := &Service{users: map[int64]*row{}}
	for id, ago := range map[int64]time.Duration{1: 3 * time.Hour, 2: time.Hour, 3: 0, 4: 2 * time.Hour, 5: 200 * time.Hour, 6: 4 * time.Hour} {
		r := &row{}
		r.ID, r.Active, r.LastSeen = id, id != 3, now.Add(-ago) // 3 may not use the server
		s.users[id] = r
	}
	if got := s.RecentViewers(now.Add(-100*time.Hour), 3); !slices.Equal(got, []int64{2, 4, 1}) {
		t.Errorf("got %v", got)
	}
	if got := s.RecentViewers(now, 3); len(got) != 0 {
		t.Errorf("nobody was seen, got %v", got)
	}
}
