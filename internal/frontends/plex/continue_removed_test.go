package plex

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type continueGateRecommender struct {
	*fakeRecommender
	continueEnabled bool
}

func (r *continueGateRecommender) HomeRowEnabled(_ context.Context, _ *core.User, _ core.HubContext, id string) bool {
	if id == "home.continue" {
		return r.continueEnabled
	}
	return true
}

func (*continueGateRecommender) ViewerHomeLayoutStamp() string { return "home-v1" }

func (*continueGateRecommender) FinalizeNeutralHome(_ context.Context, _ *core.User, _ core.HomeSituation, _ string, rows []core.NeutralHomeRow) ([]core.NeutralHomeRow, error) {
	return rows, nil
}

type providerFeature struct {
	Key  string `json:"key"`
	Type string `json:"type"`
}

func libraryProviderFeatures(t *testing.T, body []byte) []providerFeature {
	t.Helper()
	var payload struct {
		MediaContainer struct {
			MediaProvider []struct {
				Identifier string            `json:"identifier"`
				Feature    []providerFeature `json:"Feature"`
			} `json:"MediaProvider"`
		} `json:"MediaContainer"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode /media/providers: %v\n%s", err, body)
	}
	for _, provider := range payload.MediaContainer.MediaProvider {
		if provider.Identifier == "com.plexapp.plugins.library" {
			return provider.Feature
		}
	}
	t.Fatalf("missing library MediaProvider in %s", body)
	return nil
}

func TestContinueWatchingRemovedOnHome(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.srv.setRecommender(&continueGateRecommender{
		fakeRecommender: &fakeRecommender{
			home: []core.Hub{
				{ID: "home.ondeck", Title: "On Deck", Promoted: true, Items: []core.Title{bbE1}},
				{ID: "home.trending", Title: "Trending", Promoted: true, Items: []core.Title{alien}},
			},
		},
		continueEnabled: false,
	})
	f.state.set(ownerUser.ID, ws(fightClub.Key, 60000, 0))
	f.state.set(ownerUser.ID, ws(bbE1.Key, 60000, 0))

	// /media/providers must omit the continuewatching feature when disabled on Home.
	provRec := f.get(t, "/media/providers", jsonAccept...)
	if provRec.Code != http.StatusOK {
		t.Fatalf("/media/providers status = %d", provRec.Code)
	}
	for _, feat := range libraryProviderFeatures(t, provRec.Body.Bytes()) {
		if feat.Type == "continuewatching" || feat.Key == "/hubs/continueWatching" {
			t.Fatalf("/media/providers unexpectedly advertised continuewatching: %+v", feat)
		}
	}

	// /hubs and /hubs/promoted must omit home.continue and home.ondeck.
	for _, path := range []string{
		"/hubs",
		"/hubs?excludeContinueWatching=1",
		"/hubs/promoted",
		"/hubs/promoted?excludeContinueWatching=1",
	} {
		rec := f.get(t, path, jsonAccept...)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, rec.Code)
		}
		ids := hubIDs(t, rec.Body.Bytes())
		foundTrending := false
		for _, id := range ids {
			if id == "home.continue" || id == "home.ondeck" {
				t.Fatalf("%s leaked %q in hubs %v", path, id, ids)
			}
			if id == "home.trending" {
				foundTrending = true
			}
		}
		if !foundTrending {
			t.Fatalf("%s missing expected home.trending row: %v", path, ids)
		}
	}

	// /hubs/home/onDeck must return no items when Continue Watching is disabled on Home.
	homeOnDeckRec := f.get(t, "/hubs/home/onDeck", jsonAccept...)
	if homeOnDeckRec.Code != http.StatusOK {
		t.Fatalf("/hubs/home/onDeck status = %d, want 200", homeOnDeckRec.Code)
	}
	homeOnDeck := decodeJSON(t, homeOnDeckRec)
	if items, _ := homeOnDeck["Metadata"].([]any); len(items) != 0 {
		t.Fatalf("/hubs/home/onDeck leaked %d items: %v", len(items), homeOnDeck)
	}
	if size, _ := homeOnDeck["size"].(float64); size != 0 {
		t.Fatalf("/hubs/home/onDeck size = %v, want 0", homeOnDeck["size"])
	}

	// /library/onDeck remains intact for library/global callers.
	libOnDeckRec := f.get(t, "/library/onDeck", jsonAccept...)
	if libOnDeckRec.Code != http.StatusOK {
		t.Fatalf("/library/onDeck status = %d, want 200", libOnDeckRec.Code)
	}
	libOnDeck := decodeJSON(t, libOnDeckRec)
	if items, _ := libOnDeck["Metadata"].([]any); len(items) == 0 {
		t.Fatalf("/library/onDeck unexpectedly empty: %v", libOnDeck)
	}
}

func TestMediaProvidersIncludesContinueWatchingWhenEnabled(t *testing.T) {
	for _, tc := range []struct {
		name string
		rec  func(*fixture)
	}{
		{name: "default"},
		{
			name: "explicitly_enabled",
			rec: func(f *fixture) {
				f.srv.setRecommender(&continueGateRecommender{
					fakeRecommender: &fakeRecommender{},
					continueEnabled: true,
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			if tc.rec != nil {
				tc.rec(f)
			}
			rec := f.get(t, "/media/providers", jsonAccept...)
			if rec.Code != http.StatusOK {
				t.Fatalf("/media/providers status = %d", rec.Code)
			}
			features := libraryProviderFeatures(t, rec.Body.Bytes())
			const wantIndex = 7
			if len(features) <= wantIndex+1 {
				t.Fatalf("too few features: %+v", features)
			}
			if features[wantIndex-1].Type != "promoted" ||
				features[wantIndex].Type != "continuewatching" ||
				features[wantIndex].Key != "/hubs/continueWatching" ||
				features[wantIndex+1].Type != "actions" {
				t.Fatalf("unexpected feature order around continuewatching: %+v", features[wantIndex-1:wantIndex+2])
			}
		})
	}
}
