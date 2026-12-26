package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// WithSmallHostHomeRead selects bounded catalogue work for a home request.
func WithSmallHostHomeRead(ctx context.Context) context.Context {
	return core.WithSmallHostHomeRead(ctx)
}

// SmallHostHomeRead reports whether a home request uses bounded catalogue work.
func SmallHostHomeRead(ctx context.Context) bool {
	return core.SmallHostHomeRead(ctx)
}
