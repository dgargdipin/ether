package pluginitems

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// The item columns a shelf can be ordered by.
var shelfRatingSorts = []string{"released", "added_at", "rating", "sort_title", "year", "idx", "track_order"}

func init() {
	// Version 80 built fourteen rating-partitioned order indexes over
	// plugin_items in the startup migration. A shelf now reads its order
	// from its admission cell, so the version stays and builds nothing.
	store.Register("pluginitems", 80, "")
}

// shelfRatingIndex names one of the indexes version 80 used to build. They
// are dropped online from databases that have them.
func shelfRatingIndex(field, dir string) string {
	return "plugin_shelf_rating_" + field + "_" + strings.ToLower(dir)
}
