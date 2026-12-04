package plex

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

// A rule scoped to discovery hides a title from browsing only: search,
// direct lookup and playback still reach it (core.LibraryExclusion). Search
// already returns such a title, so its detail page must open too instead of
// answering 404. A rule scoped everywhere still hides the detail page.
func TestDiscoveryScopedRuleKeepsDirectLookup(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	obscure := core.LibraryExclusion{Name: "Obscure", MediaType: "movie", Match: "all", Scope: core.VisibilityDiscovery,
		Rules: []core.CollectionRule{{Field: "language", Op: "is", Value: json.RawMessage(`"fr"`)}}}
	banned := core.LibraryExclusion{Name: "Banned", MediaType: "movie", Match: "all",
		Rules: []core.CollectionRule{{Field: "language", Op: "is", Value: json.RawMessage(`"de"`)}}}
	c, err := catalog.New(db, nil, config.Catalog{}, nil,
		catalog.WithNow(func() time.Time { return fixedNow }),
		catalog.WithLibraryPolicies(catalog.LibraryPolicies{MovieRules: []core.LibraryExclusion{obscure, banned}}))
	if err != nil {
		t.Fatal(err)
	}
	listed, browseHidden, hidden := core.MovieKey(9201), core.MovieKey(9202), core.MovieKey(9203)
	for i, tt := range []core.Title{
		{Key: listed, Type: core.TypeMovie, Title: "Harbour Lights", Language: "en", Released: fixedNow.Add(-24 * time.Hour)},
		{Key: browseHidden, Type: core.TypeMovie, Title: "Les Phares", Language: "fr", Released: fixedNow.Add(-48 * time.Hour)},
		{Key: hidden, Type: core.TypeMovie, Title: "Die Leuchttürme", Language: "de", Released: fixedNow.Add(-72 * time.Hour)},
	} {
		tt.IDs.TMDB = int64(9201 + i)
		if err := c.UpsertTitle(ctx, tt, true); err != nil {
			t.Fatal(err)
		}
	}
	policy, err := safety.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	policy.SetCatalogPolicy(c.VisibleForViewer, c.DiscoveryVisibleForViewer)
	f := newFixture(func(d *testServerDeps) { d.Catalog = c })
	defer f.srv.Close()
	f.srv.setTestPolicy(policy)

	// Browsing keeps both rules.
	rec := f.get(t, "/library/sections/1/all", "Accept", "application/json", "X-Plex-Token", ownerToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("browse: %d %s", rec.Code, rec.Body.String())
	}
	var body struct{ MediaContainer model.MediaContainer }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var browsed []string
	for _, m := range body.MediaContainer.Metadata {
		browsed = append(browsed, m.RatingKey)
	}
	if len(browsed) != 1 || browsed[0] != listed.String() {
		t.Fatalf("browse = %v, want only %s", browsed, listed)
	}

	for _, tc := range []struct {
		key  core.RatingKey
		want int
	}{
		{listed, http.StatusOK},
		{browseHidden, http.StatusOK},
		{hidden, http.StatusNotFound},
	} {
		rec := f.get(t, "/library/metadata/"+tc.key.String(), "Accept", "application/json", "X-Plex-Token", ownerToken)
		if rec.Code != tc.want {
			t.Errorf("metadata %s: %d, want %d", tc.key, rec.Code, tc.want)
		}
	}
}

// Related rows on a detail page list other titles, so the opened title's
// direct lookup must not waive browsing rules for them: a discovery-hidden
// title stays out of another title's Related row.
func TestDiscoveryScopedRuleStaysHiddenInDetailRelated(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	obscure := core.LibraryExclusion{Name: "Obscure", MediaType: "movie", Match: "all", Scope: core.VisibilityDiscovery,
		Rules: []core.CollectionRule{{Field: "language", Op: "is", Value: json.RawMessage(`"fr"`)}}}
	c, err := catalog.New(db, nil, config.Catalog{}, nil,
		catalog.WithNow(func() time.Time { return fixedNow }),
		catalog.WithLibraryPolicies(catalog.LibraryPolicies{MovieRules: []core.LibraryExclusion{obscure}}))
	if err != nil {
		t.Fatal(err)
	}
	listed, browseHidden := core.MovieKey(9201), core.MovieKey(9202)
	titles := []core.Title{
		{Key: listed, Type: core.TypeMovie, Title: "Harbour Lights", Language: "en", Released: fixedNow.Add(-24 * time.Hour)},
		{Key: browseHidden, Type: core.TypeMovie, Title: "Les Phares", Language: "fr", Released: fixedNow.Add(-48 * time.Hour)},
	}
	for i, tt := range titles {
		tt.IDs.TMDB = int64(9201 + i)
		if err := c.UpsertTitle(ctx, tt, true); err != nil {
			t.Fatal(err)
		}
	}
	policy, err := safety.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	policy.SetCatalogPolicy(c.VisibleForViewer, c.DiscoveryVisibleForViewer)
	f := newFixture(func(d *testServerDeps) { d.Catalog = c })
	defer f.srv.Close()
	f.srv.setTestPolicy(policy)
	f.srv.recommender().(*fakeRecommender).related = []core.Hub{{ID: "movie.similar", Title: "More Like This", Type: core.TypeMovie, Context: "hub.movie.similar", Items: titles}}

	rec := f.get(t, "/library/metadata/"+listed.String()+"?includeRelated=1", "Accept", "application/json", "X-Plex-Token", ownerToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("metadata: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), browseHidden.String()) {
		t.Errorf("discovery-hidden title %s appears in Related of a detail page", browseHidden)
	}
}
