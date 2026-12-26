package pluginitems

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Version 78 copied every text value of every item into its own table
	// in the migration, and these components built its indexes. Shelf
	// postings replace all of it, so the versions stay and do nothing: a
	// database that never ran them has nothing to build, and one that did
	// has its table retired online.
	const order = "plugin_shelf_projection_order"
	const schemaVersion = 78
	store.RegisterAfterVersion(order, 3, "pluginitems", schemaVersion)
	store.Register(order, 1, "")
	store.Register(order, 3, "")
	store.RegisterAfterVersion(shelfProjectionBackfill, 1, order, 3)
	store.Register(shelfProjectionBackfill, 1, "")
	const seek = "plugin_shelf_projection_seek"
	store.RegisterAfterVersion(seek, 1, shelfProjectionBackfill, 1)
	store.Register(seek, 1, "")
	store.Register("pluginitems", schemaVersion, "")
}

func shelfGenresAllBlocked(values, blocked []string) bool {
	if len(values) == 0 || len(blocked) == 0 {
		return false
	}
	for _, value := range values {
		found := false
		for _, genre := range blocked {
			if strings.EqualFold(strings.TrimSpace(value), strings.TrimSpace(genre)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// shelfProjectionReady reports whether a projection the shelf readers count
// from is complete. An upgrade fills each one after the server listens, on
// either database, and records the version when the fill is done; until then
// the reader counts the items themselves.
func (s *Service) shelfProjectionReady(ctx context.Context, version int) (bool, error) {
	ready, err := s.catalogueApplied(ctx, shelfProjectionBackfill, version)
	if err != nil || !ready || version != 1 {
		return ready, err
	}
	return s.catalogueApplied(ctx, "plugin_shelf_projection_seek", 1)
}
