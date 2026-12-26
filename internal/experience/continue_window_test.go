package experience

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type windowContinueState struct {
	continueState
}

func (s windowContinueState) ContinueEpisodeAnchors(context.Context, int64, int) ([]core.HistoryEntry, error) {
	return s.history, nil
}

func (s windowContinueState) ContinueSuccessorsBefore(_ context.Context, _ int64, cutoff time.Time, accounted []core.RatingKey) (bool, error) {
	for key, status := range s.values {
		if (!status.ContinueFinished() || status.CurrentResume()) &&
			!status.LastViewedAt.Before(cutoff) && !slices.Contains(accounted, key) {
			return false, nil
		}
	}
	return true, nil
}

func TestContinueAdmittedPagePreservesFullSelection(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name    string
		reject  int64
		fave    int64
		boost   int64
		tie     bool
		walked  int
		firstID int64
	}{
		{name: "dense page", walked: 6, firstID: 1},
		{name: "sparse admission refills", reject: 7, walked: 18, firstID: 8},
		{name: "favorite in the tail", fave: 16, walked: 18, firstID: 16},
		{name: "cleared progress in the tail", boost: 16, walked: 18, firstID: 16},
		{name: "timestamp tie across the window", tie: true, walked: 18, firstID: 16},
		{name: "short final page", reject: 19, walked: 20, firstID: 20},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const want = 3
			ctx := context.Background()
			viewer := &core.User{ID: 1}
			state := windowContinueState{continueState{values: map[core.RatingKey]core.WatchStatus{}}}
			shows := map[core.RatingKey]core.RatingKey{}
			for id := int64(1); id <= 20; id++ {
				anchor, next := core.EpisodeKey(id, 1, 1), core.EpisodeKey(id, 1, 2)
				viewed := now.Add(-time.Duration(id) * time.Minute)
				if tt.tie && id <= 16 {
					viewed = now
				}
				state.history = append(state.history, core.HistoryEntry{Key: anchor, Completed: true, ViewedAt: viewed})
				state.values[anchor] = core.WatchStatus{Key: anchor, LastViewedAt: viewed, ViewCount: 1}
				shows[anchor] = core.ShowKey(id)
				if id == tt.boost {
					state.values[next] = core.WatchStatus{Key: next, LastViewedAt: now}
				}
				if tt.tie && id == 16 {
					state.values[next] = core.WatchStatus{Key: next, UpdatedAt: now}
				}
			}
			var walked []core.RatingKey
			c := Continue{
				State:       state,
				IndexedHome: func(context.Context) bool { return true },
				continueAnchorShows: func(context.Context, []core.RatingKey) (map[core.RatingKey]core.RatingKey, error) {
					return shows, nil
				},
				Now:       func() time.Time { return now },
				GetTitles: func(context.Context, []core.RatingKey) []core.Title { return nil },
				NextEpisodes: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]*core.Title, error) {
					walked = append(walked, keys...)
					out := make(map[core.RatingKey]*core.Title, len(keys))
					for _, key := range keys {
						out[key] = &core.Title{Key: core.EpisodeKey(key.TMDB(), 1, 2), ShowKey: shows[key], Type: core.TypeEpisode, Season: 1, Episode: 2}
					}
					return out, nil
				},
				Visible:            func(context.Context, *core.User, *core.Title) bool { return true },
				SameDayUnavailable: func(context.Context, *core.Title) bool { return false },
				FavoriteShowsFor: func(_ context.Context, _ *core.User, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
					favorite := core.ShowKey(tt.fave)
					if tt.fave != 0 && slices.Contains(keys, favorite) {
						return map[core.RatingKey]bool{favorite: true}, nil
					}
					return nil, nil
				},
			}
			admit := func(items []core.Title, _ map[core.RatingKey]core.WatchStatus) []core.Title {
				return slices.DeleteFunc(items, func(title core.Title) bool { return title.Key.TMDB() <= tt.reject })
			}
			got, gotState := c.AdmittedPage(ctx, viewer, want, admit)
			if len(walked) != tt.walked {
				t.Fatalf("prepared %d anchors, want %d", len(walked), tt.walked)
			}
			base, baseState := c.Row(ctx, viewer, "", 0)
			base = admit(base, baseState)
			base = base[:min(want, len(base))]
			if !slices.EqualFunc(got, base, func(a, b core.Title) bool { return a.Key == b.Key }) ||
				len(got) == 0 || got[0].Key.TMDB() != tt.firstID {
				t.Fatalf("page keys differ from full deck: got %v, want %v", got, base)
			}
			if len(gotState) != len(got) {
				t.Fatalf("got watch state for %d items on a %d item page", len(gotState), len(got))
			}
			for _, title := range got {
				if gotState[title.Key] != baseState[title.Key] {
					t.Errorf("watch state differs for %d: got %+v want %+v", title.Key, gotState[title.Key], baseState[title.Key])
				}
			}
		})
	}
}
