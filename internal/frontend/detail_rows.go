package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

func WithDetailRowSnapshot(ctx context.Context) (context.Context, func() bool) {
	return core.WithDetailRowSnapshot(ctx)
}

func IsDetailCollectionRow(id string) bool {
	return core.IsDetailCollectionRow(id)
}

func WithDetailCollectionPolicy(ctx context.Context) context.Context {
	return core.WithDetailCollectionPolicy(ctx)
}

func CollectionKey(tmdb int64) RatingKey {
	return core.CollectionKey(tmdb)
}
