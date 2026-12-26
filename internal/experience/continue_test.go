package experience

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type continueState struct {
	core.State
	statuses []core.WatchStatus
	history  []core.HistoryEntry
	values   map[core.RatingKey]core.WatchStatus
}

func (s continueState) InProgress(context.Context, int64, int) ([]core.WatchStatus, error) {
	return s.statuses, nil
}
func (s continueState) History(context.Context, int64, time.Time, int) ([]core.HistoryEntry, error) {
	return s.history, nil
}
func (s continueState) GetMany(_ context.Context, _ int64, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
	return s.values, nil
}
func (s continueState) Get(_ context.Context, _ int64, k core.RatingKey) (core.WatchStatus, error) {
	return s.values[k], nil
}

func TestContinueAdvancesAndPreservesRecency(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a, b := core.EpisodeKey(42, 1, 1), core.EpisodeKey(42, 1, 2)
	state := continueState{history: []core.HistoryEntry{{Key: a, Completed: true, ViewedAt: now}}, values: map[core.RatingKey]core.WatchStatus{a: {ViewCount: 1}}}
	c := Continue{State: state, Now: func() time.Time { return now }, GetTitles: func(context.Context, []core.RatingKey) []core.Title { return nil }, NextEpisode: func(context.Context, core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: b, Type: core.TypeEpisode, Season: 1}, nil
	}, Visible: func(context.Context, *core.User, *core.Title) bool { return true }, SameDayUnavailable: func(context.Context, *core.Title) bool { return false }, SectionAllowed: func(*core.User, core.MediaType) bool { return true }}
	titles, sts := c.InProgress(context.Background(), &core.User{ID: 1}, core.TypeShow, 10)
	if len(titles) != 1 || titles[0].Key != b || !sts[b].LastViewedAt.Equal(now) {
		t.Fatalf("unexpected result: %+v %+v", titles, sts)
	}
	state.values[a] = core.WatchStatus{} // A later unwatch must suppress advancement.
	titles, _ = c.InProgress(context.Background(), &core.User{ID: 1}, core.TypeShow, 10)
	if len(titles) != 0 {
		t.Fatalf("unwatched episode advanced: %+v", titles)
	}
}

func TestContinueIncludesPausedRewatch(t *testing.T) {
	key := core.MovieKey(42)
	status := core.WatchStatus{Key: key, ViewCount: 1, ViewOffset: 20 * time.Minute, Duration: time.Hour}
	c := Continue{
		State: continueState{statuses: []core.WatchStatus{status}},
		GetTitles: func(context.Context, []core.RatingKey) []core.Title {
			return []core.Title{{Key: key, Type: core.TypeMovie}}
		},
		Visible: func(context.Context, *core.User, *core.Title) bool { return true },
	}
	titles, watch := c.InProgress(context.Background(), &core.User{ID: 1}, core.TypeMovie, 1)
	if len(titles) != 1 || titles[0].Key != key || watch[key] != status {
		t.Fatalf("rewatch did not resume: %+v %+v", titles, watch)
	}
}

func TestContinueFiltersBeforeDedupeAndLimit(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hidden := core.EpisodeKey(42, 1, 1)
	visible := core.EpisodeKey(42, 1, 2)
	unavailable := core.EpisodeKey(43, 1, 1)
	statuses := []core.WatchStatus{{Key: hidden, LastViewedAt: now}, {Key: unavailable, LastViewedAt: now.Add(-time.Second)}, {Key: visible, LastViewedAt: now.Add(-2 * time.Second)}}
	s := continueState{statuses: statuses, values: map[core.RatingKey]core.WatchStatus{}}
	visibility := Visibility{GetTitle: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key, Type: core.TypeShow}, nil
	}, FilterAvailable: func(_ context.Context, titles []core.Title) []core.Title {
		if titles[0].Key == unavailable {
			return nil
		}
		return titles
	}}
	candidates := []core.Title{{Key: hidden, Type: core.TypeEpisode, Season: 1, Adult: true}, {Key: unavailable, Type: core.TypeEpisode, Season: 1}, {Key: visible, Type: core.TypeEpisode, Season: 1}}
	c := Continue{State: s, Now: func() time.Time { return now }, GetTitles: func(context.Context, []core.RatingKey) []core.Title { return candidates }, Visible: visibility.Visible, SectionAllowed: func(*core.User, core.MediaType) bool { return true }}
	got, state := c.InProgress(context.Background(), &core.User{ID: 1}, core.TypeShow, 1)
	if len(got) != 1 || got[0].Key != visible {
		t.Fatalf("visible item did not fill row: %+v", got)
	}
	if len(state) != 1 || state[visible].Key != visible {
		t.Fatalf("hidden watch status leaked: %+v", state)
	}
}

func TestContinueHiddenResumeDoesNotSuppressNext(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	prior := core.EpisodeKey(42, 1, 1)
	hidden := core.EpisodeKey(42, 1, 2)
	next := core.EpisodeKey(42, 1, 3)
	s := continueState{statuses: []core.WatchStatus{{Key: hidden, LastViewedAt: now}}, history: []core.HistoryEntry{{Key: prior, Completed: true, ViewedAt: now}}, values: map[core.RatingKey]core.WatchStatus{prior: {ViewCount: 1}}}
	c := Continue{State: s, Now: func() time.Time { return now }, GetTitles: func(context.Context, []core.RatingKey) []core.Title {
		return []core.Title{{Key: hidden, Type: core.TypeEpisode, Season: 1}}
	}, NextEpisode: func(context.Context, core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: next, Type: core.TypeEpisode, Season: 1}, nil
	}, Visible: func(_ context.Context, _ *core.User, t *core.Title) bool { return t.Key != hidden }, SameDayUnavailable: func(context.Context, *core.Title) bool { return false }, SectionAllowed: func(*core.User, core.MediaType) bool { return true }}
	got, state := c.InProgress(context.Background(), &core.User{ID: 1}, core.TypeShow, 1)
	if len(got) != 1 || got[0].Key != next || len(state) != 1 {
		t.Fatalf("hidden resume suppressed next: %+v %+v", got, state)
	}
}

func TestContinueHonorsInheritedPolicyAndActiveSource(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	denied := core.EpisodeKey(42, 1, 1)
	active := core.EpisodeKey(43, 1, 1)
	s := continueState{statuses: []core.WatchStatus{{Key: denied, LastViewedAt: now}, {Key: active, LastViewedAt: now.Add(-time.Second)}}, values: map[core.RatingKey]core.WatchStatus{}}
	v := Visibility{GetTitle: func(_ context.Context, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k, Type: core.TypeShow, Adult: k == core.ShowKey(42)}, nil
	}, FilterAvailable: func(_ context.Context, titles []core.Title) []core.Title { return nil }, Sessions: func() []*core.PlaySession {
		return []*core.PlaySession{{UserID: 1, Key: denied}, {UserID: 1, Key: active}}
	}}
	titles := []core.Title{{Key: denied, Type: core.TypeEpisode, Season: 1, ShowKey: core.ShowKey(42)}, {Key: active, Type: core.TypeEpisode, Season: 1, ShowKey: core.ShowKey(43)}}
	c := Continue{State: s, Now: func() time.Time { return now }, GetTitles: func(context.Context, []core.RatingKey) []core.Title { return titles }, Visible: v.Visible, SectionAllowed: func(*core.User, core.MediaType) bool { return true }}
	got, state := c.InProgress(context.Background(), &core.User{ID: 1}, core.TypeShow, 10)
	if len(got) != 1 || got[0].Key != active || len(state) != 1 {
		t.Fatalf("inherited policy or active-source exception failed: %+v %+v", got, state)
	}
}

type prefixContinueState struct {
	continueState
	limits []int
}

func (s *prefixContinueState) InProgress(_ context.Context, _ int64, limit int) ([]core.WatchStatus, error) {
	s.limits = append(s.limits, limit)
	return s.statuses[:min(limit, len(s.statuses))], nil
}

func TestContinueBackfillsPastHiddenCandidates(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	state := &prefixContinueState{}
	for i := int64(1); i <= 13; i++ {
		state.statuses = append(state.statuses, core.WatchStatus{Key: core.MovieKey(i), LastViewedAt: now.Add(-time.Duration(i) * time.Second)})
	}
	c := Continue{State: state, GetTitles: func(_ context.Context, keys []core.RatingKey) []core.Title {
		out := make([]core.Title, 0, len(keys))
		for _, key := range keys {
			out = append(out, core.Title{Key: key, Type: core.TypeMovie})
		}
		return out
	}, Visible: func(_ context.Context, _ *core.User, title *core.Title) bool { return title.Key == core.MovieKey(13) }, SectionAllowed: func(*core.User, core.MediaType) bool { return true }}
	got, statuses := c.InProgress(context.Background(), &core.User{ID: 1}, core.TypeMovie, 1)
	if len(got) != 1 || got[0].Key != core.MovieKey(13) || len(statuses) != 1 {
		t.Fatalf("missing older visible item: %+v %+v", got, statuses)
	}
	// The first slice, then the whole window once: never a reread per doubling.
	if len(state.limits) != 2 || state.limits[0] != 12 || state.limits[1] != 1000 {
		t.Fatalf("unexpected backfill requests: %v", state.limits)
	}
}

func TestContinueBackfillStopsAtBound(t *testing.T) {
	state := &prefixContinueState{}
	for i := int64(1); i <= 1100; i++ {
		state.statuses = append(state.statuses, core.WatchStatus{Key: core.MovieKey(i)})
	}
	c := Continue{State: state, GetTitles: func(_ context.Context, keys []core.RatingKey) []core.Title {
		out := make([]core.Title, 0, len(keys))
		for _, key := range keys {
			out = append(out, core.Title{Key: key, Type: core.TypeMovie})
		}
		return out
	}, Visible: func(context.Context, *core.User, *core.Title) bool { return false }, SectionAllowed: func(*core.User, core.MediaType) bool { return true }}
	got, _ := c.InProgress(context.Background(), &core.User{ID: 1}, core.TypeMovie, 1)
	if len(got) != 0 || len(state.limits) > 2 || state.limits[len(state.limits)-1] != 1000 {
		t.Fatalf("backfill exceeded its bound: %d %v", len(got), state.limits)
	}
}

func TestPrioritizeFavoriteShowsStableAndEmptyParity(t *testing.T) {
	showA, showB := core.ShowKey(1), core.ShowKey(2)
	titles := []core.Title{{Key: core.EpisodeKey(1, 1, 1), Type: core.TypeEpisode, Season: 1, ShowKey: showA}, {Key: core.MovieKey(3), Type: core.TypeMovie}, {Key: core.EpisodeKey(2, 1, 1), Type: core.TypeEpisode, Season: 1, ShowKey: showB}, {Key: core.EpisodeKey(2, 1, 2), Type: core.TypeEpisode, Season: 1, ShowKey: showB}}
	original := append([]core.Title(nil), titles...)
	PrioritizeFavoriteShows(titles, nil)
	for i := range titles {
		if titles[i].Key != original[i].Key {
			t.Fatal("empty favorites changed order")
		}
	}
	PrioritizeFavoriteShows(titles, map[core.RatingKey]bool{showB: true})
	want := []core.RatingKey{original[2].Key, original[3].Key, original[0].Key, original[1].Key}
	for i := range want {
		if titles[i].Key != want[i] {
			t.Fatalf("order %+v", titles)
		}
	}
}

func TestContinueFavoriteShowPrecedesNewerProgressAndRetainsGroupOrder(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a, b, c, d := core.EpisodeKey(1, 1, 1), core.EpisodeKey(2, 1, 1), core.EpisodeKey(3, 1, 1), core.EpisodeKey(4, 1, 1)
	statuses := []core.WatchStatus{{Key: a, LastViewedAt: now}, {Key: b, LastViewedAt: now.Add(-time.Second)}, {Key: c, LastViewedAt: now.Add(-2 * time.Second)}, {Key: d, LastViewedAt: now.Add(-3 * time.Second)}}
	svc := Continue{State: continueState{statuses: statuses}, Now: func() time.Time { return now }, GetTitles: func(_ context.Context, keys []core.RatingKey) []core.Title {
		out := make([]core.Title, 0, len(keys))
		for _, k := range keys {
			out = append(out, core.Title{Key: k, Type: core.TypeEpisode, Season: 1, ShowKey: core.ShowKey(k.TMDB())})
		}
		return out
	}, Visible: func(context.Context, *core.User, *core.Title) bool { return true }, SectionAllowed: func(*core.User, core.MediaType) bool { return true }}
	wantBase := []core.RatingKey{a, b, c, d}
	base, _ := svc.InProgress(context.Background(), &core.User{ID: 1}, core.TypeShow, 4)
	for i := range wantBase {
		if base[i].Key != wantBase[i] {
			t.Fatalf("baseline %+v", base)
		}
	}
	svc.FavoriteShowsFor = func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error) {
		return map[core.RatingKey]bool{core.ShowKey(2): true, core.ShowKey(4): true}, nil
	}
	got, _ := svc.InProgress(context.Background(), &core.User{ID: 1}, core.TypeShow, 3)
	want := []core.RatingKey{b, d, a}
	for i := range want {
		if got[i].Key != want[i] {
			t.Fatalf("favorite order %+v", got)
		}
	}
}

func TestContinueUnrestrictedKeepsPrefixAndState(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a, b, denied := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	state := &prefixContinueState{continueState: continueState{statuses: []core.WatchStatus{{Key: a, LastViewedAt: now}, {Key: b, LastViewedAt: now.Add(-time.Second)}, {Key: denied, LastViewedAt: now.Add(-2 * time.Second)}}}}
	c := Continue{State: state, Now: func() time.Time { return now }, Unrestricted: func(*core.User) bool { return true }, Visible: func(context.Context, *core.User, *core.Title) bool { return false }, SectionAllowed: func(*core.User, core.MediaType) bool { return true }, GetTitles: func(_ context.Context, keys []core.RatingKey) []core.Title {
		out := make([]core.Title, 0, len(keys))
		for _, k := range keys {
			out = append(out, core.Title{Key: k, Type: core.TypeMovie})
		}
		return out
	}}
	titles, statuses := c.InProgress(context.Background(), &core.User{ID: 1}, core.TypeMovie, 2)
	if len(titles) != 2 || titles[0].Key != a || titles[1].Key != b || len(statuses) != 3 {
		t.Fatalf("titles=%+v state=%+v", titles, statuses)
	}
	if len(state.limits) != 1 || state.limits[0] != 14 {
		t.Fatalf("unexpected backfill: %v", state.limits)
	}
}

func TestContinueShelfFiltersBeforeOverflow(t *testing.T) {
	now := time.Now()
	keys := []core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)}
	statuses := []core.WatchStatus{{Key: keys[0], LastViewedAt: now}, {Key: keys[1], LastViewedAt: now.Add(-time.Second)}, {Key: keys[2], LastViewedAt: now.Add(-2 * time.Second)}}
	c := Continue{State: continueState{statuses: statuses}, Unrestricted: func(*core.User) bool { return true }, SectionAllowed: func(*core.User, core.MediaType) bool { return true }, GetTitles: func(context.Context, []core.RatingKey) []core.Title {
		return []core.Title{{Key: keys[0], Type: core.TypeMovie}, {Key: keys[1], Type: core.TypeMovie}, {Key: keys[2], Type: core.TypeMovie}}
	}}
	viewer := &core.User{ID: 1}
	items, state, more := c.Shelf(context.Background(), viewer, core.TypeMovie, 1)
	if len(items) != 1 || items[0].Key != keys[0] || !more || len(state) != 3 {
		t.Fatalf("items=%v state=%v more=%v", items, state, more)
	}
	c.Filter = func(_ context.Context, got *core.User, items []core.Title) []core.Title {
		if got != viewer || len(items) != 3 {
			t.Fatalf("wrong preference input: %v %v", got, items)
		}
		return items[1:]
	}
	items, _, more = c.Shelf(context.Background(), viewer, core.TypeMovie, 1)
	if len(items) != 1 || items[0].Key != keys[1] || !more {
		t.Fatalf("filtered items=%v more=%v", items, more)
	}
}
