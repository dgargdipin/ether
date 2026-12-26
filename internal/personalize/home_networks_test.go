package personalize

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type networkCardsFixture struct {
	core.CollectionLayoutSource
	visible map[core.RatingKey]*core.Collection
	keys    []core.RatingKey
}

func (s networkCardsFixture) HomeNetworkKeys() []core.RatingKey { return s.keys }

func (s networkCardsFixture) CollectionCardHeaders(_ context.Context, _ *core.User, keys []core.RatingKey) (map[core.RatingKey]*core.Collection, error) {
	out := map[core.RatingKey]*core.Collection{}
	for _, key := range keys {
		if card := s.visible[key]; card != nil {
			out[key] = card
		}
	}
	return out, nil
}

func (s networkCardsFixture) FindCollectionCardKeys(context.Context, string, int) ([]core.RatingKey, error) {
	return nil, errors.New("network cards must use the network source")
}

func TestHomeDesignerNetworksUsesVisibleCardsInConfiguredOrder(t *testing.T) {
	ctx := t.Context()
	a, b, hidden := core.HomeNetworkKey(1), core.HomeNetworkKey(2), core.HomeNetworkKey(3)
	source := networkCardsFixture{
		keys: []core.RatingKey{b, hidden, a},
		visible: map[core.RatingKey]*core.Collection{
			a: {Key: a, Title: "Harbor TV"},
			b: {Key: b, Title: "Summit Channel"},
		},
	}
	e, err := New(Options{DB: store.OpenTest(t), Catalog: newFakeCatalog(time.Now()), Collections: source})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	viewer := &core.User{ID: 1}
	hc := core.NewHubContext(time.Now(), "Vela", "web", "")
	hubs := e.CollectionCardHubs(ctx, viewer, hc, 10)
	if len(hubs) != 1 || len(hubs[0].Collections) != 2 ||
		hubs[0].Collections[0].Key != b || hubs[0].Collections[1].Key != a {
		t.Fatalf("unexpected Networks row: %+v", hubs)
	}
	if _, err := e.CollectionPageFor(ctx, viewer, hc, hubs[0].ID, hidden); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("hidden network opened: %v", err)
	}
	layout, err := e.CollectionPageFor(ctx, viewer, hc, hubs[0].ID, b)
	if err != nil {
		t.Fatal(err)
	}
	ranked := []core.Title{{Key: core.ShowKey(2)}, {Key: core.ShowKey(1)}}
	rows := e.CollectionRows(ctx, layout, hc.Now, ranked, nil)
	if len(rows) != 1 || !rows[0].Present.Numbered || rows[0].Title != "Trending on Summit Channel" ||
		len(rows[0].Items) != 2 || rows[0].Items[0].Key != ranked[0].Key {
		t.Fatalf("unexpected collection layout: %+v", rows)
	}
}
