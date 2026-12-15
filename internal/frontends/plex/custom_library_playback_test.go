package plex

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type customPlaybackLibraries struct{ frontend.Experience }

func (customPlaybackLibraries) PublishedViews(context.Context) ([]frontend.View, error) {
	return []frontend.View{
		{ID: "1", Name: "Movies", Native: "movie"},
		{ID: "2", Name: "TV Shows", Native: "show"},
		{ID: "3", Name: "Kids Movies", Native: "movie"},
		{ID: "4", Name: "Kids TV Shows", Native: "show"},
	}, nil
}

func (customPlaybackLibraries) LibraryBrowseFilter(_ context.Context, _ *core.User, _ string, f core.Filter) (core.Filter, bool, error) {
	return f, false, nil
}

func (customPlaybackLibraries) LibraryMembers(_ context.Context, id core.LibraryID, keys []core.RatingKey) (map[core.RatingKey]bool, bool, error) {
	members := map[core.RatingKey]bool{}
	for _, key := range keys {
		switch id {
		case 3:
			members[key] = key == fightClub.Key
		case 4:
			members[key] = key == breakingBad.Key ||
				(key.Kind() == core.KindSeason || key.Kind() == core.KindEpisode) && key.TMDB() == breakingBad.Key.TMDB()
		}
	}
	return members, id == 3 || id == 4, nil
}

func TestCustomLibraryOnlyPlayback(t *testing.T) {
	viewer := friendUser
	viewer.AllowedLibraries = []core.LibraryID{3, 4}
	f := newFixture(func(d *testServerDeps) {
		setDepsAuth(d, &fakeAuth{users: map[string]core.User{friendToken: viewer}})
	})
	defer f.srv.Close()
	f.srv.bindHost(frontend.Host{Experience: customPlaybackLibraries{f.srv.exp()}})
	headers := map[string]string{"X-Plex-Token": friendToken, "Accept": "application/json"}

	for _, tc := range []struct {
		name       string
		seed, play core.RatingKey
		want       int
	}{
		{"movie", fightClub.Key, fightClub.Key, http.StatusOK},
		{"show", breakingBad.Key, bbE1.Key, http.StatusOK},
		{"outside", alien.Key, alien.Key, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := "/library/metadata/" + tc.seed.String()
			form := "item"
			if tc.seed.Kind() == core.KindShow {
				form, path = "directory", path+"/children"
				for _, key := range []core.RatingKey{tc.seed, bbS1.Key} {
					children := f.request(t, http.MethodGet, "/library/metadata/"+key.String()+"/children", headers)
					if children.Code != http.StatusOK || decodeJSON(t, children)["size"] == float64(0) {
						t.Fatalf("children of %s returned %d: %s", key, children.Code, children.Body)
					}
				}
			}
			uri := "library://test/" + form + "/" + url.PathEscape(path)
			queue := f.request(t, http.MethodPost, "/playQueues?type=video&uri="+url.QueryEscape(uri), headers)
			if queue.Code != tc.want {
				t.Errorf("queue returned %d, want %d: %s", queue.Code, tc.want, queue.Body)
			} else if tc.want == http.StatusOK {
				mc := decodeJSON(t, queue)
				items, _ := mc["Metadata"].([]any)
				id, _ := mc["playQueueID"].(float64)
				if len(items) == 0 || items[0].(map[string]any)["ratingKey"] != tc.play.String() || id == 0 {
					t.Fatalf("queue did not select %s: %s", tc.play, queue.Body)
				}
				if fetched := f.request(t, http.MethodGet, fmt.Sprintf("/playQueues/%d", int64(id)), headers); fetched.Code != http.StatusOK {
					t.Errorf("queue fetch returned %d: %s", fetched.Code, fetched.Body)
				}
			}
			decision := f.request(t, http.MethodGet, "/video/:/transcode/universal/decision?directPlay=1&path="+url.QueryEscape("/library/metadata/"+tc.play.String()), headers)
			if decision.Code != tc.want {
				t.Errorf("decision returned %d, want %d: %s", decision.Code, tc.want, decision.Body)
			} else if tc.want == http.StatusOK {
				items, _ := decodeJSON(t, decision)["Metadata"].([]any)
				if len(items) == 0 || items[0].(map[string]any)["ratingKey"] != tc.play.String() {
					t.Errorf("decision did not select %s: %s", tc.play, decision.Body)
				}
			}
		})
	}
}
