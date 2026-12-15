package plex

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type sectionCollectionScopeFixture struct {
	playlistScopedExperience
	read func(frontend.CollectionQuery) frontend.CollectionPage
}

func (f sectionCollectionScopeFixture) Collections(_ context.Context, _ *frontend.Viewer, _ frontend.Device, q frontend.CollectionQuery) (frontend.CollectionPage, error) {
	return f.read(q), nil
}

func TestSectionCollectionsUseLibraryMembership(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	var calls int
	f.srv.bindHost(frontend.Host{Experience: sectionCollectionScopeFixture{
		playlistScopedExperience: playlistScopedExperience{f.srv.exp()},
		read: func(q frontend.CollectionQuery) frontend.CollectionPage {
			calls++
			if q.ViewID != "1001" || !q.IndexedOnly {
				t.Fatalf("collection query = %+v", q)
			}
			const title = "Family Collection"
			if q.MatchTitle != nil && !q.MatchTitle(title) {
				return frontend.CollectionPage{}
			}
			return frontend.CollectionPage{Items: []core.Collection{{
				Key: core.SmartKey(11), Kind: "smart", Type: core.TypeMovie, Title: title, ChildCount: 1,
			}}, Total: 1}
		},
	}})
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/library/sections/1001/collection", true},
		{"/library/sections/1001/collections", true},
		{"/library/sections/1001/all?type=18", true},
		{"/library/sections/1001/collections?title=Missing", false},
	} {
		rec := f.get(t, tc.path, "Accept", "application/json")
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Family Collection") != tc.want {
			t.Fatalf("%s: HTTP %d %s", tc.path, rec.Code, rec.Body.String())
		}
		if tc.want {
			var body struct {
				MediaContainer struct {
					Metadata []struct {
						Key, Smart, Content string
						LibrarySectionID    int
					}
				}
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			entries := body.MediaContainer.Metadata
			if len(entries) != 1 || entries[0].LibrarySectionID != 1001 ||
				entries[0].Smart != "1" ||
				entries[0].Content != "server://"+f.srv.identity().MachineIdentifier+"/com.plexapp.plugins.library"+entries[0].Key {
				t.Fatalf("smart collection has incorrect library or content URI: %s", rec.Body)
			}
		}
	}
	if calls != 4 {
		t.Fatalf("scoped collection reads = %d, want 4", calls)
	}
}
