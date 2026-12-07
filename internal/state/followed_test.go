package state

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestFollowedShowsGroupsEpisodesByViewerAndShow(t *testing.T) {
	// OpenTest runs on PostgreSQL too when the PostgreSQL test helper sets it up.
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := &at
	s := New(store.OpenTest(t), Options{Now: func() time.Time { return *now }})
	start := *now
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.Scrobble(ctx, 1, core.EpisodeKey(100, 1, 1)))
	*now = start.Add(time.Hour)
	must(s.Scrobble(ctx, 1, core.EpisodeKey(100, 2, 3)))
	must(s.Progress(ctx, 2, core.EpisodeKey(200, 1, 1), 10*time.Minute, time.Hour, "playing"))
	*now = start.Add(2 * time.Hour)
	must(s.Scrobble(ctx, 1, core.MovieKey(300))) // movies are not shows
	must(s.Scrobble(ctx, 1, core.EpisodeKey(400, 1, 1)))
	must(s.Unscrobble(ctx, 1, core.EpisodeKey(400, 1, 1))) // nothing watched any more

	got, err := s.FollowedShows(ctx, start.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	want := []ShowActivity{
		{UserID: 1, Show: core.ShowKey(100), LastViewed: start.Add(time.Hour)},
		{UserID: 2, Show: core.ShowKey(200), LastViewed: start.Add(time.Hour)},
	}
	if len(got) != len(want) {
		t.Fatalf("followed: %+v", got)
	}
	for _, w := range want {
		found := false
		for _, g := range got {
			found = found || (g.UserID == w.UserID && g.Show == w.Show && g.LastViewed.Equal(w.LastViewed))
		}
		if !found {
			t.Fatalf("missing %+v in %+v", w, got)
		}
	}
	later, err := s.FollowedShows(ctx, start.Add(30*time.Minute))
	if err != nil || len(later) != 2 {
		t.Fatalf("since filter: %+v %v", later, err)
	}
	none, err := s.FollowedShows(ctx, start.Add(3*time.Hour))
	if err != nil || len(none) != 0 {
		t.Fatalf("future since: %+v %v", none, err)
	}
}

func TestCalendarFollowedReadsOnlyCandidateActivity(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := New(db, Options{})
	viewer := int64(1)
	watchedShow, resumedShow, otherShow := core.ShowKey(1), core.ShowKey(2), core.ShowKey(3)
	movie := core.MovieKey(8)
	// The fourth row has state but no play activity. The fifth row belongs
	// to another viewer, even though the episode key is in a requested range.
	_, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count,view_offset_ns)
		VALUES (1,?,1,0),(1,?,0,100),(1,?,1,0),(1,?,0,0),(2,?,1,0)`,
		core.EpisodeKey(1, 0, 4), core.EpisodeKey(2, 1, 2), movie,
		core.EpisodeKey(3, 1, 1), core.EpisodeKey(3, 1, 2))
	if err != nil {
		t.Fatal(err)
	}
	keys := []core.RatingKey{watchedShow, resumedShow, otherShow}
	for i := int64(100); i < 210; i++ {
		keys = append(keys, core.ShowKey(i))
	}
	keys = append(keys, movie, movie, core.MovieKey(9))
	got, err := s.CalendarFollowed(ctx, viewer, keys)
	if err != nil || len(got) != 3 || !got[watchedShow] || !got[resumedShow] || !got[movie] {
		t.Fatalf("unexpected followed keys: %v, %v", got, err)
	}
}
