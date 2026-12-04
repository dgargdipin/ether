package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// HomeRow is one row of a designed page.
type HomeRow = core.HomeRow

type CollectionLayout struct {
	Collection Collection
	Rows       []HomeRow
}

type CollectionLayoutReader interface {
	OpenCollectionLayout(context.Context, *Viewer, Device, RatingKey, string) (CollectionLayout, error)
}
