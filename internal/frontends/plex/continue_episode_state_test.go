package plex

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type onDeckStateRead struct {
	viewer int64
	keys   []core.RatingKey
}

type recordingOnDeckState struct {
	*completedEpisodeState
	reads []onDeckStateRead
}

func (s *recordingOnDeckState) GetMany(ctx context.Context, viewer int64, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
	s.reads = append(s.reads, onDeckStateRead{viewer, slices.Clone(keys)})
	return s.fakeState.GetMany(ctx, viewer, keys)
}

func TestSectionOnDeckBatchesFallbackEpisodeState(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	// The fake catalogue has no stored episode batch, so the history
	// candidates must use the ordinary ordered list of each show's episodes.
	history := &completedEpisodeState{fakeState: f.state}
	state := &recordingOnDeckState{completedEpisodeState: history}
	f.srv.setState(state)
	var anchors, episodes []core.RatingKey
	var want []string
	const shows = 12
	for i := range shows {
		id := int64(400 - i)
		show, season := core.ShowKey(id), core.SeasonKey(id, 1)
		f.catalog.titles[show] = core.Title{Key: show, Type: core.TypeShow, Title: "Series"}
		f.catalog.titles[season] = core.Title{Key: season, Type: core.TypeSeason, ShowKey: show, Season: 1, Title: "Season"}
		f.catalog.children[show] = []core.RatingKey{season}
		watched := 1 + i%2
		if i == shows-1 {
			watched = 3 // A finished series must leave the deck.
		}
		at := fixedNow.Add(-time.Duration(i) * time.Minute)
		for number := 1; number <= 3; number++ {
			key := core.EpisodeKey(id, 1, number)
			f.catalog.titles[key] = core.Title{Key: key, Type: core.TypeEpisode, ShowKey: show,
				Season: 1, Episode: number, Title: "Episode", Released: fixedNow.Add(-48 * time.Hour)}
			f.catalog.children[season] = append(f.catalog.children[season], key)
			episodes = append(episodes, key)
			switch {
			case number <= watched:
				status := ws(key, 0, 2)
				status.LastViewedAt, status.UpdatedAt = at, at
				state.set(ownerUser.ID, status)
			case number == watched+1:
				want = append(want, key.String())
			}
		}
		anchor := core.EpisodeKey(id, 1, watched)
		anchors = append(anchors, anchor)
		history.entries = append(history.entries, core.HistoryEntry{Key: anchor, Completed: true, ViewedAt: at})
	}

	response := f.get(t, "/library/sections/2/onDeck?X-Plex-Container-Size=12", jsonAccept...)
	if response.Code != http.StatusOK {
		t.Fatalf("On Deck status = %d: %s", response.Code, response.Body.String())
	}
	rows, _ := decodeJSON(t, response)["Metadata"].([]any)
	var got []string
	for _, row := range rows {
		got = append(got, row.(map[string]any)["ratingKey"].(string))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("On Deck episode order = %v, want %v", got, want)
	}
	if len(state.reads) != 2 {
		t.Fatalf("watch reads = %d, want one anchor read and one fallback episode read", len(state.reads))
	}
	for i, keys := range [][]core.RatingKey{anchors, episodes} {
		read := state.reads[i]
		if read.viewer != ownerUser.ID || !slices.Equal(read.keys, keys) {
			t.Fatalf("read %d = %+v, want viewer %d with keys %v", i, read, ownerUser.ID, keys)
		}
	}
}
