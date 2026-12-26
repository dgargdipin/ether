package vela

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type networkLogoGrants struct{ frontend.ImageGrants }

func (networkLogoGrants) SignPage(ctx context.Context, req frontend.ImagePageRequest) ([]frontend.ImageBatchItem, error) {
	if !frontend.CollectionCardArtwork(ctx) {
		return nil, nil
	}
	for _, kind := range req.Kinds {
		if kind == frontend.ImageLogo {
			return []frontend.ImageBatchItem{{Item: req.Titles[0].Key, Images: []frontend.GrantedImage{{
				Image: frontend.Image{Kind: frontend.ImageLogo, Path: "fixture-logo"}, Secret: "fixture-grant",
			}}}}, nil
		}
	}
	return nil, nil
}

func TestBootstrapNetworkUsesCollectionEntryAndLogo(t *testing.T) {
	key := core.HomeNetworkKey(7)
	card := core.Collection{Key: key, Title: "Harbor TV", Kind: "network"}
	mounted, err := (Frontend{ReplayKey: make([]byte, 32)}).Mount(t.Context(), frontend.Host{
		Identity: identityFake{}, Sessions: frontendtest.Sessions{}, ImageGrants: networkLogoGrants{},
		Experience: frontendtest.Experience{RowsFunc: func(_ context.Context, q frontend.RowRequest) ([]frontend.Row, error) {
			if q.HomeFallbackOnly {
				return nil, nil
			}
			return []frontend.Row{{ID: "home.rnetworks", Title: "Networks", Purpose: frontend.RowCollection,
				Entries: []frontend.RowEntry{{Kind: frontend.RowEntryCollection, Collection: &card}},
			}}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mounted.Close(context.Background()) })
	req := httptest.NewRequest(http.MethodGet, "/vela/v0/bootstrap", nil)
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("X-Vela-Device-Id", "device")
	rec := httptest.NewRecorder()
	mounted.Handler().ServeHTTP(rec, req)
	var wire struct {
		Rows []struct {
			Items []struct {
				ID, TargetID, Kind, Name string
				ItemCount                *int
				Artwork                  []struct{ Kind string }
			}
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &wire); rec.Code != http.StatusOK || err != nil || len(wire.Rows) != 1 || len(wire.Rows[0].Items) != 1 {
		t.Fatalf("status=%d wire=%s", rec.Code, rec.Body)
	}
	item := wire.Rows[0].Items[0]
	id := ids.RatingKeyGUID(key)
	if item.Kind != "collection" || item.ID != id || item.TargetID != id || item.Name != card.Title || item.ItemCount != nil ||
		len(item.Artwork) != 1 || item.Artwork[0].Kind != "logo" {
		t.Fatalf("unexpected network card: %+v", item)
	}
}
