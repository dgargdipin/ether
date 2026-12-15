package admin

import (
	"encoding/base64"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

type catalogCursor struct {
	Key   core.RatingKey `json:"key"`
	Query string         `json:"query"`
}

func encodeCatalogCursor(q core.BrowseQuery, key core.RatingKey) string {
	raw, _ := json.Marshal(catalogCursor{key, core.BrowseContinuationKey(q)})
	return base64.RawURLEncoding.EncodeToString(raw)
}
func decodeCatalogCursor(raw string, q core.BrowseQuery) (core.RatingKey, error) {
	if len(raw) > 512 {
		return 0, errors.New("Invalid cursor")
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return 0, errors.New("Invalid cursor")
	}
	var cursor catalogCursor
	if json.Unmarshal(data, &cursor) != nil || cursor.Key <= 0 || cursor.Query != core.BrowseContinuationKey(q) {
		return 0, errors.New("The filters changed. Restart browsing")
	}
	return cursor.Key, nil
}
