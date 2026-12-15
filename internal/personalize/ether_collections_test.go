package personalize

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

type scopedRowCollections struct {
	collections.Service
	specs map[string]*core.CollectionSpec
}

func (s *scopedRowCollections) EtherRowSpec(_ context.Context, id string) *core.CollectionSpec {
	return s.specs[id]
}

func TestApplyEtherCollectionsPluginShelfContentScope(t *testing.T) {
	const plugin, shelf, lib = "plugin.example", "featured", core.LibraryID(42)
	cs := &scopedRowCollections{specs: map[string]*core.CollectionSpec{
		shelfCollectionID(plugin, shelf): {
			MediaType: "mixed", ContentScope: []string{"movie", "show"}, Sort: "source",
			Sources: []core.CollectionSource{{Kind: collections.EtherRowSource(SourceShelf), List: plugin}},
		},
		etherRowCollectionID(KindTrending): {
			MediaType: "movie", ContentScope: []string{"movie"}, Sort: "source",
			Sources: []core.CollectionSource{{Kind: collections.EtherRowSource(KindTrending)}},
		},
	}}
	e := &Engine{opts: Options{
		Collections: cs,
		PageLibraries: func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{{ID: lib, PluginID: plugin, Shelves: []core.ParamOption{{Value: shelf}}}}
		},
	}, log: quietLogger()}
	own := core.Title{Key: core.PluginKey(1), Type: core.TypeMovie, ItemRef: core.NewItemRef(plugin, "film", "1")}
	other := core.Title{Key: core.PluginKey(2), Type: core.TypeMovie, ContentKind: core.PluginMediaType("other.example", "film")}
	movie := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie}
	rows := []core.HomeRow{
		{HubID: "plugin:42:shelf:featured", Kind: SourceShelf, Library: lib, Items: []core.Title{own, other}},
		{HubID: "trending", Kind: KindTrending, Items: []core.Title{own, other, movie}},
	}
	pl := &pagePlan{page: core.RowPage{Key: core.LibraryPage(lib, "featured")}}
	got := e.applyEtherCollections(t.Context(), pl, nil, core.HubContext{Now: testNow}, rows)
	for i, want := range []core.RatingKey{own.Key, movie.Key} {
		if row := got[i]; len(row.Items) != 1 || row.Items[0].Key != want || row.Hub.ItemCount != 1 || !row.Hub.CollectionEdited {
			t.Errorf("row %s = %+v, want one filtered item %s", row.HubID, row, want)
		}
	}
}
