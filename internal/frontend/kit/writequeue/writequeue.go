// Package writequeue provides retrying persistence for frontend-owned records.
package writequeue

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

type Queue[K comparable, V any] = store.Outbox[K, V]
type Options[K comparable, V any] = store.OutboxOptions[K, V]

func New[K comparable, V any](opts Options[K, V]) *Queue[K, V] {
	return store.NewOutbox(opts)
}

func Retry(ctx context.Context, timeout time.Duration, write func(context.Context) error) error {
	return store.RetryWrite(ctx, timeout, write)
}
