package plex

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/personalize"
	watchstate "github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// customHomeContinueExperience reads membership by the item's own key, as the
// server does: the custom library lists one show and its episodes.
type customHomeContinueExperience struct{ customTVContinueExperience }

func (customHomeContinueExperience) LibraryMembers(_ context.Context, id core.LibraryID, keys []core.RatingKey) (map[core.RatingKey]bool, bool, error) {
	members := map[core.RatingKey]bool{}
	for _, key := range keys {
		if key == breakingBad.Key || key.Kind() == core.KindEpisode && key.Parent().Parent() == breakingBad.Key {
			members[key] = true
		}
	}
	return members, id == 4, nil
}

// A viewer who can open only a custom library still gets Continue Watching on
// Home for that library's titles, and never for titles outside it.
func TestCustomLibraryViewerHomeContinueWatching(t *testing.T) {
	ctx := context.Background()
	viewer := friendUser
	viewer.AllowedLibraries = []core.LibraryID{4}
	f := newFixture(func(d *testServerDeps) {
		setDepsAuth(d, &fakeAuth{users: map[string]core.User{friendToken: viewer}})
	})
	defer f.srv.Close()
	db := store.OpenTest(t)
	st := watchstate.New(db, watchstate.Options{Now: func() time.Time { return fixedNow }})
	defer st.Close(ctx)
	f.srv.setState(st)

	otherShow, otherEpisode := breakingBad, bbE1
	otherShow.Key = core.ShowKey(77)
	otherEpisode.Key, otherEpisode.ShowKey = core.EpisodeKey(77, 1, 1), otherShow.Key
	f.catalog.titles[otherShow.Key], f.catalog.titles[otherEpisode.Key] = otherShow, otherEpisode
	for _, key := range []core.RatingKey{bbE1.Key, otherEpisode.Key} {
		if err := st.Progress(ctx, viewer.ID, key, 10*time.Minute, time.Hour, "stopped"); err != nil {
			t.Fatal(err)
		}
	}
	e, err := personalize.New(personalize.Options{
		DB: db, Catalog: f.catalog, State: st, Now: func() time.Time { return fixedNow },
		RefreshEvery: -1, LibrarySections: func(context.Context) map[int]core.MediaType {
			return map[int]core.MediaType{2: core.TypeShow, 4: core.TypeShow}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	f.srv.setRecommender(e)
	f.srv.setDiscovery((&discovery.Features{Personal: personalize.NewDiscovery(db, f.catalog, st, nil)}).Frontend())
	f.srv.bindHost(frontend.Host{Experience: customHomeContinueExperience{customTVContinueExperience{f.srv.exp()}}})

	for _, path := range []string{"/hubs?count=12", "/hubs/promoted?count=12", "/hubs/home/continueWatching", "/hubs/continueWatching/items"} {
		t.Run(path, func(t *testing.T) {
			rec := f.get(t, path, "Accept", "application/json", "X-Plex-Token", friendToken)
			var body struct{ MediaContainer model.MediaContainer }
			if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != 200 || err != nil {
				t.Fatalf("HTTP %d, decode error %v", rec.Code, err)
			}
			items := body.MediaContainer.Metadata
			for _, hub := range body.MediaContainer.Hub {
				if hub.HubIdentifier == "home.continue" || hub.HubIdentifier == "continueWatching" {
					items = append(items, hub.Metadata...)
				}
			}
			if len(items) != 1 || items[0].RatingKey != bbE1.Key.String() {
				t.Fatalf("Continue Watching has %d items, want only %s", len(items), bbE1.Key)
			}
		})
	}
}
