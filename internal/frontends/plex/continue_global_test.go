package plex

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type continuePluginExperience struct{ *pluginParentBatchExperience }

type recordingContinueExperience struct {
	frontend.Experience
	pages []int
}

func (e *recordingContinueExperience) NewContinue(opts frontend.ContinueOptions) frontend.Continue {
	return recordingContinue{Continue: e.Experience.NewContinue(opts), pages: &e.pages}
}

type recordingContinue struct {
	frontend.Continue
	pages *[]int
}

func (c recordingContinue) AdmittedPage(ctx context.Context, user *core.User, want int, admit func([]core.Title, map[core.RatingKey]core.WatchStatus) []core.Title) ([]core.Title, map[core.RatingKey]core.WatchStatus) {
	*c.pages = append(*c.pages, want)
	items, state := c.Row(ctx, user, "", 0)
	items = admit(items, state)
	return items[:min(want, len(items))], state
}

func TestGlobalContinueWatchingRequestsOverflowAndKeepsFlatTotal(t *testing.T) {
	exp := &recordingContinueExperience{}
	f := newFixture(func(d *testServerDeps) {
		exp.Experience = d.experienceService()
		d.Host.Experience = exp
	})
	defer f.srv.Close()
	const token = "restricted-continue-page"
	viewer := core.User{ID: 88, AllowedLibraries: []core.LibraryID{1}}
	f.srv.testAuth().users[token] = viewer

	f.state.set(viewer.ID, ws(fightClub.Key, 600000, 0))
	older := ws(alien.Key, 600000, 0)
	older.LastViewedAt = fixedNow.Add(-2 * time.Hour)
	f.state.set(viewer.ID, older)

	hub := decodeJSON(t, f.get(t, "/hubs/continueWatching?count=1", "Accept", "application/json", "X-Plex-Token", token))["Hub"].([]any)[0].(map[string]any)
	items, _ := hub["Metadata"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["ratingKey"] != fightClub.Key.String() || hub["more"] != true {
		t.Fatalf("wrapped page: %+v", hub)
	}
	flat := decodeJSON(t, f.get(t, "/hubs/continueWatching/items?count=1", "Accept", "application/json", "X-Plex-Token", token))
	if flat["totalSize"] != float64(2) || flat["size"] != float64(1) {
		t.Fatalf("flat page: %+v", flat)
	}
	if !slices.Equal(exp.pages, []int{2}) {
		t.Fatalf("page selection requests = %v, want the wrapped page and its overflow item only", exp.pages)
	}
}

func (*continuePluginExperience) PublishedViews(context.Context) ([]frontend.View, error) {
	return []frontend.View{
		{ID: "1", LibraryID: 1, Name: "Movies", Type: core.TypeMovie, Native: plexBaseMovie},
		{ID: "2", LibraryID: 2, Name: "TV Shows", Type: core.TypeShow, Native: plexBaseShow},
		{ID: "7", LibraryID: 7, Name: "Clips", Type: core.TypeMovie, Virtual: true, KindKey: "clips", PluginID: "studio", Native: plexBaseMovie},
	}, nil
}

type editedContinueRecommender struct {
	*fakeRecommender
	spec core.CollectionSpec
	t    *testing.T
}

func (r *editedContinueRecommender) ApplyEtherHubCollection(ctx context.Context, user *core.User, hc core.HubContext, hub core.Hub) core.Hub {
	service := &collections.Service{}
	items, err := service.FilterEtherRow(ctx, r.spec, user, hc.Now, hub.Items)
	if err != nil {
		r.t.Errorf("filter Continue Watching: %v", err)
	}
	hub.Items = items
	hub.CollectionEdited = true
	return hub
}

func TestGlobalContinueWatchingFillsAfterEditedRowAdmission(t *testing.T) {
	items := make(map[core.RatingKey]core.Title)
	edit := &editedContinueRecommender{
		fakeRecommender: &fakeRecommender{},
		spec: core.CollectionSpec{
			MediaType: "mixed", ContentScope: []string{"movie", "show"}, Sort: "source",
		},
		t: t,
	}
	exp := &continuePluginExperience{&pluginParentBatchExperience{pluginBrowseExperience: &pluginBrowseExperience{items: items}}}
	f := newFixture(func(d *testServerDeps) {
		d.Recommender = edit
		exp.Experience = d.experienceService()
		d.Host.Experience = exp
	})
	defer f.srv.Close()

	var pluginKeys, episodeKeys []string
	for i := range 28 {
		key := core.PluginKey(int64(i + 1))
		items[key] = core.Title{Key: key, Type: core.TypeMovie, LibraryID: 7, Title: "Clip"}
		status := ws(key, 600000, 0)
		status.LastViewedAt = fixedNow.Add(-time.Duration(i+1) * time.Minute)
		f.state.set(ownerUser.ID, status)
		pluginKeys = append(pluginKeys, key.String())
	}
	for i := range 12 {
		id := int64(100 + i)
		show, episode := core.ShowKey(id), core.EpisodeKey(id, 1, 1)
		f.catalog.titles[show] = core.Title{Key: show, Type: core.TypeShow, Title: "Series"}
		f.catalog.titles[episode] = core.Title{Key: episode, ShowKey: show, Type: core.TypeEpisode, Season: 1, Episode: 1, Title: "Episode"}
		status := ws(episode, 600000, 0)
		status.LastViewedAt = fixedNow.Add(-time.Duration(i+30) * time.Minute)
		f.state.set(ownerUser.ID, status)
		episodeKeys = append(episodeKeys, episode.String())
	}

	check := func(path string, want []string, wrapped bool) {
		t.Helper()
		result := f.get(t, path, jsonAccept...)
		if result.Code != 200 {
			t.Fatalf("%s returned %d: %s", path, result.Code, result.Body)
		}
		page := decodeJSON(t, result)
		if wrapped {
			page = page["Hub"].([]any)[0].(map[string]any)
		}
		var got []string
		rows, _ := page["Metadata"].([]any)
		for _, row := range rows {
			item := row.(map[string]any)
			key := item["ratingKey"].(string)
			got = append(got, key)
			if slices.Contains(pluginKeys, key) && item["type"] != "movie" {
				t.Errorf("plugin %s has wire type %v", key, item["type"])
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s returned %v, want %v", path, got, want)
		}
	}

	check("/hubs/continueWatching?contentDirectoryID=1,2,7&count=20", pluginKeys[:20], true)
	check("/hubs/continueWatching?count=1", pluginKeys[:1], true)
	check("/hubs/continueWatching?contentDirectoryID=7&count=1", pluginKeys[:1], true)
	edit.spec.ExcludeKeys = pluginKeys
	check("/hubs/continueWatching?contentDirectoryID=1,2,7&count=20", episodeKeys, true)
	check("/hubs/continueWatching?count=1", episodeKeys[:1], true)
	check("/hubs/continueWatching/items", episodeKeys, false)
	if exp.singles != 0 {
		t.Errorf("used %d single-item plugin lookups", exp.singles)
	}
}
