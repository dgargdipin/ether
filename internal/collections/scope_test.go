package collections_test

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestCollectionLibraryScope(t *testing.T) {
	ctx := context.Background()
	want := core.MovieKey(2)
	svc, _ := setup(t, collections.WithScopeMembers(func(_ context.Context, id core.LibraryID, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
		out := map[core.RatingKey]bool{}
		for _, key := range keys {
			if id == 7 && key == want {
				out[key] = true
			}
		}
		return out, nil
	}))
	sp := core.CollectionSpec{
		Name: "Scoped collection", MediaType: "movie", ContentScope: []string{"library:7"},
		LocalOnly: true, Limit: 1,
	}
	preview, err := svc.Preview(ctx, sp, 10)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Total != 1 || len(preview.Items) != 1 || preview.Items[0].Key != want {
		t.Fatalf("scoped preview: %+v", preview)
	}
	saved, err := svc.CreateSpec(ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.ContentScope) != 1 || saved.ContentScope[0] != "library:7" {
		t.Fatalf("stored scope: %v", saved.ContentScope)
	}
	row, err := svc.LayoutRow(ctx, nil, core.HubContext{}, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row == nil || len(row.Hub.Items) != 1 || row.Hub.Items[0].Key != want {
		t.Fatalf("scoped row: %+v", row)
	}
}
