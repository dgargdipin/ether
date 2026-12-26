package adapters_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/store"
)

type shelfViewerPolicy struct {
	rules *libraryfilter.Filter
}

func (p shelfViewerPolicy) Allowed(*core.User, *core.Title) bool {
	return true
}

func (p shelfViewerPolicy) PluginTitleCataloguePolicy(*core.User) libraryfilter.PluginTitlePolicy {
	return libraryfilter.PluginTitlePolicy{Rules: p.rules, AllowOwnerIncludes: true}
}

func TestPluginShelfBatchAppliesViewerRulesAndPageExclusions(t *testing.T) {
	h := newKindTestHarness(t, 0, nil)
	ctx := t.Context()
	const pluginID = "ether.test-shelf-policy"
	decl := plugins.MediaKindMeta{
		Key: "clips", Label: "Clips", Media: "video",
		Library: plugins.KindLibraryDecl{Name: "Shelf policy clips"},
		Levels:  []plugins.KindLevel{{Key: "clip", Label: "Clip", Playable: true}},
		Fields: []plugins.KindField{
			{Key: "genre", Label: "Genre", Type: "string", Indexed: true},
			{Key: "contentRating", Label: "Rating", Type: "string", Indexed: true},
		},
		Present: core.Presentations{Plex: &core.PlexPresentation{Base: "movie"}},
		Sync:    plugins.KindSyncDecl{Mode: plugins.KindSyncPush},
	}
	root := t.TempDir()
	lib, err := h.catalog.RegisterHostKind(ctx, adapters.HostKind{
		PluginID: pluginID, Kind: decl, Root: func() string { return root },
		Resolve: func(context.Context, core.KindItem) ([]core.PlayableSource, error) {
			return nil, core.ErrSourceUnavailable
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var items []core.KindItem
	for i := range 100 {
		genre, rating, year := "Drama", "PG", 2025
		switch {
		case i < 25:
			rating = "R"
		case i < 50:
			genre = "Horror"
		case i < 75:
			year = 1999
		}
		items = append(items, core.KindItem{
			ID: fmt.Sprintf("clip-%03d", i), Level: "clip", Title: fmt.Sprintf("Clip %03d", i),
			Year: year, Released: int64(1_700_000_000 - i), Playable: true,
			Fields: map[string]json.RawMessage{"genre": json.RawMessage(fmt.Sprintf("%q", genre)), "contentRating": json.RawMessage(fmt.Sprintf("%q", rating))},
		})
	}
	if _, err := h.items.UpsertItems(ctx, pluginID, decl.Key, items); err != nil {
		t.Fatal(err)
	}
	rules, err := libraryfilter.CompilePolicy([]core.LibraryExclusion{{
		Action: "hide", MediaType: "movie", Match: "all",
		Rules: []core.CollectionRule{{Field: "year", Op: "is", Value: json.RawMessage(`1999`)}},
	}}, "show")
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 2, Username: "shelf-viewer", MaxContentRating: "PG"}
	h.users[viewer.ID] = viewer
	svc := h.experienceFor(t, "plex", func(deps *experience.ServiceDeps) {
		deps.Visibility.Policy = shelfViewerPolicy{rules: rules}
		deps.ViewerRules = func(*core.User) (int64, bool) { return 1, true }
		deps.PageExclusions = func(context.Context, *core.User, core.MediaType) experience.LibraryPageExclusions {
			return experience.LibraryPageExclusions{ExcludeGenres: []string{"Horror"}, RecordingCopiesInSQL: true}
		}
	})
	policy := (shelfViewerPolicy{rules: rules}).PluginTitleCataloguePolicy(viewer)
	policy.RatingCap, policy.BlockedGenres = viewer.MaxContentRating, []string{"Horror"}
	if err := h.catalog.PublishViewerShelfAdmission(ctx, lib, viewer.ID, policy); err != nil {
		t.Fatal(err)
	}
	newest := func() []core.Title {
		t.Helper()
		result, err := svc.PluginLibraryRows(ctx, viewer, core.Device{}, fmt.Sprint(lib.ID), "")
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range result.Rows {
			if row.Purpose == frontend.RowRecentlyReleased {
				if len(row.Items) != 20 {
					t.Fatalf("newest shelf contains %d titles, want 20", len(row.Items))
				}
				return row.Items
			}
		}
		t.Fatal("newest shelf missing")
		return nil
	}
	first := newest()
	for i, title := range first {
		if want := fmt.Sprintf("Clip %03d", 75+i); title.Title != want {
			t.Fatalf("newest shelf item %d = %q, want %q", i, title.Title, want)
		}
	}
	ref := core.NewItemRef(pluginID, decl.Key, "clip-050")
	stored, err := h.items.GetByRefsWithoutArt(ctx, []core.ItemRef{ref})
	if err != nil {
		t.Fatal(err)
	}
	key := stored[ref].Item.Key
	if key == 0 {
		t.Fatal("owner include fixture missing")
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO catalog_owner_includes(key) VALUES(?)", key); err != nil {
		t.Fatal(err)
	}
	if err := store.MaintainPluginShelves(ctx, tx, store.DialectOf(h.db), key); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := newest()[0].Key; got != key {
		t.Fatalf("owner include needs to update the published generation: got %v, want %v", got, key)
	}
	if err := h.state.SetRecordingPreference(ctx, viewer.ID, lib.ID, "fixture-recording", first[0].Key, []core.RatingKey{key}); err != nil {
		t.Fatal(err)
	}
	if got := newest()[0].Key; got != first[0].Key {
		t.Fatalf("recording preference needs to update the published generation: got %v, want %v", got, first[0].Key)
	}
}
