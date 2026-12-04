package adapters_test

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// catalogRulesApply mirrors experience.pluginCatalogRulesApply: catalogue
// hide rules can judge a query unless every level it reads projects neither
// movie nor show; unknown (ok false or no types) means they might.
func catalogRulesApply(types []core.MediaType, ok bool) bool {
	if !ok || len(types) == 0 {
		return true
	}
	for _, t := range types {
		if t == core.TypeMovie || t == core.TypeShow {
			return true
		}
	}
	return false
}

func TestKindCatalogBrowseMediaTypes(t *testing.T) {
	h := newKindTestHarness(t, 250*time.Millisecond, nil)
	const pluginID = "community.example.music-types"
	installStudioManifest(t, h.mgr, map[string]any{
		"id": pluginID, "version": "1.0.0", "name": "Music Types",
		"ether": map[string]any{
			"protocol": 1, "kind": "content", "summary": "Music level types",
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"catalog_provider"},
			"contributes": map[string]any{"mediaKinds": []any{map[string]any{
				"key": "music", "label": "Music", "media": "music",
				"library": map[string]any{"name": "Music", "card": "square"},
				"levels": []any{
					map[string]any{"key": "artist", "label": "Artist", "container": true},
					map[string]any{"key": "album", "label": "Album", "parent": "artist", "container": true},
					map[string]any{"key": "track", "label": "Track", "parent": "album", "playable": true},
					map[string]any{"key": "concert", "label": "Concert", "parent": "artist", "media": "video", "role": "concert", "playable": true},
				},
				"present": map[string]any{
					"vela":         map[string]any{"type": "shows"},
					"plex":         map[string]any{"base": "artist"},
					"mediaBrowser": map[string]any{"collectionType": "music"},
				},
				"browse": map[string]any{"sorts": []string{"title"}},
				"sync":   map[string]any{"mode": "push"},
			}}},
		},
	}, nil)
	lib := pluginLibraryOf(t, h, pluginID)
	ctx := context.Background()

	person := frontend.ItemQuery{}
	person.Filter.Person = 1

	cases := []struct {
		name      string
		q         frontend.ItemQuery
		wantOK    bool
		want      core.MediaType // a type that must be reported (when wantOK)
		wantApply bool
	}{
		{"album level", frontend.ItemQuery{Level: "album"}, true, core.TypeSeason, false},
		{"track level", frontend.ItemQuery{Level: "track"}, true, core.TypeEpisode, false},
		{"typed album, recursive", frontend.ItemQuery{Types: []core.MediaType{"album"}, Recursive: true}, true, core.TypeSeason, false},
		{"typed track, recursive", frontend.ItemQuery{Types: []core.MediaType{"track"}, Recursive: true}, true, core.TypeEpisode, false},
		{"root level", frontend.ItemQuery{}, true, core.TypeShow, true},
		{"video level projects movie", frontend.ItemQuery{Level: "concert"}, true, core.TypeMovie, true},
		{"unknown level", frontend.ItemQuery{Level: "nope"}, false, "", true},
		{"no level matches the types", frontend.ItemQuery{Types: []core.MediaType{"bogus"}, Recursive: true}, false, "", true},
		{"any level (person)", person, true, core.TypeShow, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			types, ok := h.catalog.BrowseMediaTypes(ctx, lib, tc.q)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v (types %v), want %v", ok, types, tc.wantOK)
			}
			if tc.wantOK {
				found := false
				for _, ty := range types {
					found = found || ty == tc.want
				}
				if !found {
					t.Fatalf("types = %v, want %s among them", types, tc.want)
				}
			}
			if got := catalogRulesApply(types, ok); got != tc.wantApply {
				t.Fatalf("rules apply = %v (types %v, ok %v), want %v", got, types, ok, tc.wantApply)
			}
		})
	}
}
