package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// LibraryScanner exposes real paths for administrator requests and admits
// scans to the host's background worker. The caller filters locations by its
// visible views and passes only authorized item keys.
type LibraryScanner interface {
	Locations(context.Context) (map[core.LibraryID][]string, error)
	ItemPaths(context.Context, []RatingKey) (map[RatingKey]string, error)
	QueueScan(full bool, paths []string) bool
}
