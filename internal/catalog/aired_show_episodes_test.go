package catalog_test

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAiredShowEpisodes(t *testing.T) {
	// Season 2 premiered 2026-03-01 with S02E01 on 03-01, S02E02 on 03-10, and S02E03 undated.
	clock := &testClock{t: time.Date(2026, 3, 5, 12, 0, 0, 0, time.UTC)}
	fake := &returningSeries{}
	cat, _ := newAiredCatalog(t, fake.server(t), clock)
	ctx := context.Background()

	showKey := core.ShowKey(700)
	// Publish the show and season summaries before exercising the episode read.
	if _, err := cat.RefreshTitle(ctx, showKey, true); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.Grandchildren(ctx, showKey); err != nil {
		t.Fatal(err)
	}
	// Grandchildren can return stored summaries while episode fills finish.
	cat.WaitRefreshes()

	gotEarly, err := cat.AiredShowEpisodes(ctx, []core.RatingKey{showKey, core.ShowKey(999999)})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(gotEarly[showKey])
	wantEarly := []core.RatingKey{
		core.EpisodeKey(700, 0, 1),
		core.EpisodeKey(700, 1, 1),
		core.EpisodeKey(700, 1, 2),
		core.EpisodeKey(700, 2, 1),
	}
	if !reflect.DeepEqual(gotEarly[showKey], wantEarly) {
		t.Fatalf("2026-03-05 AiredShowEpisodes(%v) = %v, want %v", showKey, gotEarly[showKey], wantEarly)
	}
	if len(gotEarly[core.ShowKey(999999)]) != 0 {
		t.Fatalf("unexpected episodes for missing show: %v", gotEarly[core.ShowKey(999999)])
	}

	// Bad Monkey case: one server has every aired regular episode before
	// S02E02 airs. Another server holding S02E02 cannot complete that copy.
	copies := make(map[core.RatingKey]map[int64]core.StepAsideShowCopy)
	for _, ep := range wantEarly[1:] {
		core.AddStepAsideEpisode(copies, 1, showKey, ep)
	}
	newEpisode := core.EpisodeKey(700, 2, 2)
	core.AddStepAsideEpisode(copies, 2, showKey, newEpisode)
	held := core.StepAsideHeld{Rev: 1, Shows: []core.RatingKey{showKey}, ShowCopies: copies}
	var index core.StepAsideTVIndex
	checkHidden := func(want bool) {
		t.Helper()
		hidden, err := index.Refresh(ctx, cat, held, clock.now().Unix())
		if _, got := hidden[showKey]; err != nil || got != want {
			t.Fatalf("hidden = %v, want %v (error %v)", got, want, err)
		}
	}
	checkHidden(true)

	// Advancing past S02E02's 2026-03-10 air date includes S02E02 without network
	// calls, while undated S02E03 remains excluded.
	clock.set(time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC))
	gotLate, err := cat.AiredShowEpisodes(ctx, []core.RatingKey{showKey})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(gotLate[showKey])
	wantLate := []core.RatingKey{
		core.EpisodeKey(700, 0, 1),
		core.EpisodeKey(700, 1, 1),
		core.EpisodeKey(700, 1, 2),
		core.EpisodeKey(700, 2, 1),
		core.EpisodeKey(700, 2, 2),
	}
	if !reflect.DeepEqual(gotLate[showKey], wantLate) {
		t.Fatalf("2026-03-15 AiredShowEpisodes(%v) = %v, want %v", showKey, gotLate[showKey], wantLate)
	}
	checkHidden(false)
	copies = make(map[core.RatingKey]map[int64]core.StepAsideShowCopy)
	for _, ep := range wantLate[1:] {
		core.AddStepAsideEpisode(copies, 1, showKey, ep)
	}
	held.Rev++
	held.ShowCopies = copies
	checkHidden(true)

}

func TestAiredEpisodesWaitForSeasonPublication(t *testing.T) {
	now := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
	db := store.OpenTest(t)
	c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := t.Context()
	show := core.ShowKey(700)
	season := core.SeasonKey(700, 1)
	first := core.EpisodeKey(700, 1, 1)
	second := core.EpisodeKey(700, 1, 2)
	started := now.AddDate(0, 0, -1)
	for _, title := range []core.Title{
		{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: 700}, Title: "Show", Released: started},
		{Key: season, Type: core.TypeSeason, ShowKey: show, ShowIDs: core.IDs{TMDB: 700}, Season: 1, Title: "Season", Released: started, ChildCount: 2},
		{Key: first, Type: core.TypeEpisode, ShowKey: show, ShowIDs: core.IDs{TMDB: 700}, Season: 1, Episode: 1, Title: "Episode", Released: started},
	} {
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	versions, err := c.StepAsideEpisodeVersions(ctx, []core.RatingKey{show})
	if err != nil {
		t.Fatal(err)
	}
	aired, err := c.AiredShowEpisodes(ctx, []core.RatingKey{show})
	if err != nil || !slices.Equal(aired[show], []core.RatingKey{first, second}) {
		t.Fatalf("undetailed season must use its summary: %v, %v", aired, err)
	}
	schedules, err := c.StepAsideAiredEpisodes(ctx, []core.RatingKey{show})
	copy := core.StepAsideShowCopy{Episodes: map[core.RatingKey]struct{}{first: {}}}
	if err != nil || !schedules[show].Provisional || schedules[show].Counts(copy).Complete() {
		t.Fatalf("partial mirror claimed complete: %v, %v", schedules, err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE catalog_titles SET detail=1 WHERE key=?", season); err != nil {
		t.Fatal(err)
	}
	published, err := c.StepAsideEpisodeVersions(ctx, []core.RatingKey{show})
	if err != nil || published[show] <= versions[show] {
		t.Fatalf("season publication did not invalidate Step Aside: %v -> %v, %v", versions, published, err)
	}
	aired, err = c.AiredShowEpisodes(ctx, []core.RatingKey{show})
	if err != nil || !slices.Equal(aired[show], []core.RatingKey{first}) {
		t.Fatalf("detailed season must use its mirror: %v, %v", aired, err)
	}
}
