package stremio

import (
	"errors"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const collectionCatalogPrefix = "ether-collection-"

func collectionKeyFromCatalog(id string) frontend.RatingKey {
	raw, ok := strings.CutPrefix(id, collectionCatalogPrefix)
	if !ok {
		return 0
	}
	key, err := frontend.ParseRatingKey(raw)
	if err != nil || key.Kind() != frontend.KindSmart || key.IsEphemeral() {
		return 0
	}
	return key
}

func collectionMediaType(typ string) frontend.MediaType {
	if typ == "series" {
		return frontend.TypeShow
	}
	return frontend.TypeMovie
}

// Stremio represents collections as named catalogs in its Discover menu.
func (i *instance) collectionCatalogs(r *http.Request, viewer *frontend.Viewer, device frontend.Device) ([]any, error) {
	catalogs, err := i.readCollectionCatalogs(r, viewer, device)
	if errors.Is(err, frontend.ErrRowViewStale) {
		return i.readCollectionCatalogs(r, viewer, device)
	}
	return catalogs, err
}

func (i *instance) readCollectionCatalogs(r *http.Request, viewer *frontend.Viewer, device frontend.Device) ([]any, error) {
	const limit = 100
	var catalogs []any
	query := frontend.CollectionQuery{AuthoredOnly: true, ServerOnly: true, NoTotal: true, Limit: limit}
	for {
		page, err := i.host.Experience.Collections(r.Context(), viewer, device, query)
		if err != nil {
			return nil, err
		}
		for _, col := range page.Items {
			if col.Key.Kind() != frontend.KindSmart || col.Key.IsEphemeral() || col.OwnerUserID != 0 {
				continue
			}
			typ := "movie"
			if col.Type == frontend.TypeShow {
				typ = "series"
			}
			catalogs = append(catalogs, map[string]any{
				"type": typ, "id": collectionCatalogPrefix + col.Key.String(), "name": col.Title,
				"extra": []any{map[string]any{"name": "skip"}},
			})
		}
		query.Offset += len(page.Items)
		if len(page.Items) < limit || query.Offset > page.Total {
			return catalogs, nil
		}
		query.Revision = page.Revision
	}
}
