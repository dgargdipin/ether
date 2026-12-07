package plex

import (
	"context"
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
			return frontend.CollectionPage{Items: []core.Collection{{
				Key: core.CollectionKey(11), Type: core.TypeMovie, Title: "Family Collection", ChildCount: 1,
			}}, Total: 1}
		},
	}})
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/library/sections/1001/collection", true},
		{"/library/sections/1001/collections", true},
		{"/library/sections/1001/collections?title=Missing", false},
	} {
		rec := f.get(t, tc.path, "Accept", "application/json")
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Family Collection") != tc.want {
			t.Fatalf("%s: HTTP %d %s", tc.path, rec.Code, rec.Body.String())
		}
	}
	if calls != 3 {
		t.Fatalf("scoped collection reads = %d, want 3", calls)
	}
}
