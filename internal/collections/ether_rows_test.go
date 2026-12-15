package collections

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEtherRowSeedEditReset(t *testing.T) {
	ctx := context.Background()
	s := &Service{db: stampsDB(t), now: time.Now, kinds: NewKindRegistry()}
	info := core.RowSourceInfo{Kind: "trending", Title: "Trending"}
	if err := s.RegisterEtherRow(info, nil); err != nil {
		t.Fatal(err)
	}
	src := core.CollectionSource{Kind: EtherRowSource(info.Kind)}
	seed := func() {
		t.Helper()
		if err := s.EnsureEtherRow(ctx, "ether-row-trending", info.Title, src, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	seed()
	sp, err := s.GetSpec(ctx, "ether-row-trending")
	if err != nil || !sp.BuiltIn || sp.BrowseInApps || sp.Sort != "source" {
		t.Fatalf("seed: %+v, %v", sp, err)
	}
	sp.Sort, sp.Limit = "title", 1
	saved, err := s.UpdateSpec(ctx, sp.ID, *sp)
	if err != nil {
		t.Fatal(err)
	}
	seed()
	edited, err := s.GetSpec(ctx, saved.ID)
	if err != nil || edited.Sort != "title" || edited.Limit != 1 {
		t.Fatalf("second seed overwrote changes: %+v, %v", edited, err)
	}
	reset, err := s.ResetEtherRow(ctx, sp.ID)
	if err != nil || reset.Sort != "source" || reset.Limit != 0 || reset.RatingKey != sp.RatingKey {
		t.Fatalf("reset: %+v, %v", reset, err)
	}
	if err := s.DeleteSpec(ctx, sp.ID); !errors.Is(err, ErrBuiltIn) {
		t.Fatalf("delete: %v", err)
	}
}

func TestEtherRowFiltersBeforeSortAndLimit(t *testing.T) {
	s := &Service{}
	titles := []core.Title{
		{Key: core.MovieKey(10), Type: core.TypeMovie, Title: "Zoo", Genres: []string{"Drama"}},
		{Key: core.MovieKey(11), Type: core.TypeMovie, Title: "A Comedy", Genres: []string{"Comedy"}},
		{Key: core.MovieKey(12), Type: core.TypeMovie, Title: "Apple", Genres: []string{"Drama"}},
	}
	sp := core.CollectionSpec{MediaType: MediaMixed, Match: MatchAll, Sort: "title", Limit: 1,
		Rules: []core.CollectionRule{{Field: "genre", Op: "is", Value: json.RawMessage(`"Drama"`)}}}
	got, err := s.FilterEtherRow(context.Background(), sp, nil, time.Now(), titles)
	if err != nil || len(got) != 1 || got[0].Key != titles[2].Key {
		t.Fatalf("filtered: %+v, %v", got, err)
	}
}

func TestEtherRowPluginCollections(t *testing.T) {
	ctx := t.Context()
	s := &Service{db: stampsDB(t), now: time.Now, kinds: NewKindRegistry()}
	src := core.CollectionSource{Kind: EtherRowSource("shelf"), Params: map[string]string{"shelf": "award-winners"}}
	if err := s.EnsureEtherRow(ctx, "ether-row-shelf--legacy", "award-winners", src, "", ""); err != nil {
		t.Fatal(err)
	}
	src.List = "org.example.cinema"
	plugins := map[string]EtherRowPlugin{src.List: {Name: "Cinema Guide", Enabled: true}}
	s.SetEtherRowPlugins(func(context.Context) (map[string]EtherRowPlugin, error) { return plugins, nil })
	const id = "ether-row-shelf--scoped"
	if err := s.EnsureEtherRow(ctx, id, "Award Winners", src, "", "ether-row-shelf--legacy"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSpec(ctx, id)
	if err != nil || got.Name != "Award Winners" || got.RowPluginName != "Cinema Guide" || got.Updates != "live" {
		t.Fatalf("plugin shelf = %+v, %v", got, err)
	}
	plugins[src.List] = EtherRowPlugin{Name: "Cinema Guide"}
	if _, err := s.GetSpec(ctx, id); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("disabled plugin shelf still visible: %v", err)
	}
	delete(plugins, src.List)
	if err := s.PruneEtherRowPlugins(ctx); err != nil {
		t.Fatal(err)
	}
	if s.EtherRowSpec(ctx, id) != nil || s.EtherRowSpec(ctx, "ether-row-shelf--legacy") != nil {
		t.Fatal("orphaned generated shelf still stored")
	}
}

func TestEnsureEtherRowRepairsLegacyPluginShelfScope(t *testing.T) {
	ctx := t.Context()
	s := &Service{db: stampsDB(t), now: time.Now}
	const shelfID, genericID = "ether-row-shelf--example", "ether-row-trending"
	src := core.CollectionSource{Kind: EtherRowSource("shelf"), List: "plugin.example", Params: map[string]string{"shelf": "featured"}}
	seed := func() {
		t.Helper()
		if err := s.EnsureEtherRow(ctx, shelfID, "Featured", src, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	seed()
	shelf := s.EtherRowSpec(ctx, shelfID)
	if shelf == nil || !shelf.HasUnrestrictedRowContent() {
		t.Fatalf("new plugin shelf scope: %+v", shelf)
	}
	legacy := *shelf
	legacy.ContentScope = []string{MediaMovie, MediaShow}
	oldDefault, err := specJSON(legacy)
	if err != nil {
		t.Fatal(err)
	}
	legacy.Name, legacy.Limit = "My shelf", 7
	oldSaved, err := specJSON(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE collections_specs SET spec_json=? WHERE slug=?", oldSaved, shelfID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE collections_meta SET v=? WHERE k=?", oldDefault, "default:"+shelfID); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureEtherRow(ctx, genericID, "Trending", core.CollectionSource{Kind: EtherRowSource("trending")}, "", ""); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		seed()
		shelf = s.EtherRowSpec(ctx, shelfID)
		if shelf == nil || !shelf.HasUnrestrictedRowContent() || shelf.Name != legacy.Name || shelf.Limit != legacy.Limit {
			t.Fatalf("repaired shelf scope and owner edits: %+v", shelf)
		}
	}
	if generic := s.EtherRowSpec(ctx, genericID); generic == nil || !slices.Equal(generic.ContentScope, legacy.ContentScope) {
		t.Fatalf("generic row scope: %+v", generic)
	}
}
