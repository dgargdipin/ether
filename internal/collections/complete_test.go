package collections_test

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestCompleteListRespectsCancellation(t *testing.T) {
	svc, _ := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.ListComplete(ctx, nil, core.TypeMovie); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled complete list: %v", err)
	}
}

func TestCompleteListingsSkipUnbuiltCollections(t *testing.T) {
	svc, _ := setup(t)
	ctx := t.Context()
	picks := []core.CollectionSource{{Kind: "titles", Keys: []string{core.ShowKey(50).String()}}}
	if _, err := svc.CreateSpecDeferred(ctx, spec("Pending picks", "show", picks)); err != nil {
		t.Fatal(err)
	}
	built, err := svc.CreateSpec(ctx, spec("Published picks", "show", picks))
	if err != nil {
		t.Fatal(err)
	}
	if built.LastBuiltAt == nil {
		if _, err := svc.Rebuild(ctx, built.ID); err != nil {
			t.Fatal(err)
		}
	}
	published := core.WithPublishedCollectionReads(ctx)
	items, err := svc.ListComplete(published, nil, core.TypeShow)
	if err != nil || len(items) != 1 || items[0].Title != "Published picks" || items[0].ChildCount != 1 {
		t.Fatalf("published collections = %+v, err = %v", items, err)
	}
	found, err := svc.FindVisible(published, nil, core.TypeShow, func(c core.Collection) (bool, error) {
		return c.Title == "Published picks", nil
	})
	if err != nil || !found {
		t.Fatalf("FindVisible = %v, err = %v", found, err)
	}
}
