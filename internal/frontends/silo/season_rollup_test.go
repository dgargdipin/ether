package silo

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestRollupSeasonsMarksFullyWatchedSeasons(t *testing.T) {
	eps := []frontend.Title{
		{Key: 1, Type: "episode", Season: 1},
		{Key: 2, Type: "episode", Season: 1},
		{Key: 3, Type: "episode", Season: 2},
		{Key: 4, Type: "episode", Season: 2},
	}
	states := map[frontend.RatingKey]frontend.WatchStatus{
		1: {ViewCount: 1}, 2: {ViewCount: 2},
		3: {ViewCount: 1}, 4: {ViewOffset: 60e9},
	}
	got := rollupSeasons(eps, states)
	if got[1]["played"] != true || got[1]["is_in_progress"] != false || got[1]["unplayed_count"] != 0 {
		t.Fatalf("season 1 = %v", got[1])
	}
	if got[2]["played"] != false || got[2]["is_in_progress"] != true || got[2]["watched_count"] != 1 || got[2]["in_progress_count"] != 1 {
		t.Fatalf("season 2 = %v", got[2])
	}
}

type seasonState struct {
	Played     bool `json:"played"`
	InProgress bool `json:"is_in_progress"`
	Watched    int  `json:"watched_count"`
	Unplayed   int  `json:"unplayed_count"`
}

// seasonFixture serves one series through the seasons route and records what
// the rollup read.
type seasonFixture struct {
	seasons   []core.Title
	episodes  []core.Title
	watched   func(core.RatingKey) core.WatchStatus
	truncated bool
	inexact   bool

	episodeReads int
	stateKeys    map[core.RatingKey]bool
}

func (f *seasonFixture) read(t *testing.T) map[int]*seasonState {
	t.Helper()
	f.stateKeys = map[core.RatingKey]bool{}
	exp := frontendtest.Experience{
		ChildrenFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, _ frontend.RatingKey, q frontend.ItemQuery) (core.Page, error) {
			if !q.Recursive {
				return core.Page{Items: f.seasons, Total: len(f.seasons), TotalExact: true}, nil
			}
			f.episodeReads++
			// The route never returns more than 200 children at once.
			start := min(q.Offset, len(f.episodes))
			end := min(start+min(max(q.Limit, 1), 200), len(f.episodes))
			return core.Page{Items: f.episodes[start:end], Total: len(f.episodes), TotalExact: !f.inexact, ScanTruncated: f.truncated}, nil
		},
		UserDataFunc: func(_ context.Context, _ *frontend.Viewer, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
			out := map[core.RatingKey]core.WatchStatus{}
			for _, key := range keys {
				f.stateKeys[key] = true
				if f.watched != nil {
					out[key] = f.watched(key)
				}
			}
			return out, nil
		},
	}
	viewer := &frontend.Viewer{ID: 7}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity:   testDeviceIdentity(frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, viewer),
		Experience: exp,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v2/catalog/series/"+ids.RatingKeyGUID(core.ShowKey(91759))+"/seasons", nil)
	r.Header.Set("Authorization", "Bearer grant")
	r.Header.Set("X-Silo-Device-Id", "tv")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	var body struct {
		Items []struct {
			Season   int          `json:"season_number"`
			UserData *seasonState `json:"user_data"`
		} `json:"items"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("seasons %d: %s", w.Code, w.Body.String())
	}
	out := map[int]*seasonState{}
	for _, item := range body.Items {
		out[item.Season] = item.UserData
	}
	return out
}

func testSeason(n int) core.Title {
	return core.Title{Key: core.SeasonKey(91759, n), Type: core.TypeSeason, Season: n}
}

func testEpisodes(season, count int) []core.Title {
	out := make([]core.Title, 0, count)
	for n := 1; n <= count; n++ {
		out = append(out, core.Title{Key: core.EpisodeKey(91759, season, n), Type: core.TypeEpisode, Season: season, Episode: n})
	}
	return out
}

func TestSeasonWatchStateReadsPastTwoHundredEpisodes(t *testing.T) {
	last := core.EpisodeKey(91759, 2, 30)
	for _, inexact := range []bool{false, true} {
		f := &seasonFixture{
			seasons:  []core.Title{testSeason(1), testSeason(2)},
			episodes: append(testEpisodes(1, 190), testEpisodes(2, 30)...),
			inexact:  inexact,
			watched: func(key core.RatingKey) core.WatchStatus {
				if key == last {
					return core.WatchStatus{ViewOffset: time.Minute}
				}
				return core.WatchStatus{ViewCount: 1}
			},
		}
		got := f.read(t)
		if got[1] == nil || !got[1].Played || got[1].Watched != 190 {
			t.Fatalf("inexact=%v season 1 = %+v", inexact, got[1])
		}
		// Only the episode past the first 200 tells season 2 is unfinished.
		if got[2] == nil || got[2].Played || !got[2].InProgress || got[2].Watched != 29 || got[2].Unplayed != 1 {
			t.Fatalf("inexact=%v season 2 = %+v", inexact, got[2])
		}
	}
}

func TestSeasonWatchStateLeftOutWhenEpisodesAreTruncated(t *testing.T) {
	f := &seasonFixture{
		seasons: []core.Title{testSeason(1)}, episodes: testEpisodes(1, 3), truncated: true,
		watched: func(core.RatingKey) core.WatchStatus { return core.WatchStatus{ViewCount: 1} },
	}
	if got := f.read(t); got[1] != nil {
		t.Fatalf("a truncated read still judged the season: %+v", got[1])
	}
}

func TestSeasonWatchStateIgnoresUnairedAndUnrenderedEpisodes(t *testing.T) {
	aired := testEpisodes(1, 2)
	future := core.Title{Key: core.EpisodeKey(91759, 1, 3), Type: core.TypeEpisode, Season: 1, Episode: 3, Released: time.Now().Add(48 * time.Hour)}
	hidden := testEpisodes(5, 1)
	announced := core.Title{Key: core.EpisodeKey(91759, 2, 1), Type: core.TypeEpisode, Season: 2, Episode: 1, Released: time.Now().Add(48 * time.Hour)}
	f := &seasonFixture{
		seasons:  []core.Title{testSeason(1), testSeason(2)},
		episodes: append(append(aired, future, announced), hidden...),
		watched:  func(core.RatingKey) core.WatchStatus { return core.WatchStatus{ViewCount: 1} },
	}
	got := f.read(t)
	if got[1] == nil || !got[1].Played || got[1].Watched != 2 {
		t.Fatalf("season 1 = %+v", got[1])
	}
	if got[2] != nil {
		t.Fatalf("a season with nothing aired is not watched: %+v", got[2])
	}
	for _, key := range []core.RatingKey{future.Key, announced.Key, hidden[0].Key} {
		if f.stateKeys[key] {
			t.Errorf("watch state was read for %v", key)
		}
	}
}

func TestSeasonWatchStateSkippedWithoutSeasons(t *testing.T) {
	for name, children := range map[string][]core.Title{
		"empty":    nil,
		"episodes": testEpisodes(1, 2),
	} {
		f := &seasonFixture{seasons: children, episodes: testEpisodes(1, 2)}
		f.read(t)
		if f.episodeReads != 0 {
			t.Errorf("%s page: %d recursive reads, want none", name, f.episodeReads)
		}
	}
}
