package catalog

import (
	"errors"

	"github.com/braedonsaunders/ether/internal/tmdb"
)

type refreshOutcome uint8

const (
	refreshDeferred refreshOutcome = iota
	refreshProcessed
	refreshRemoved // provider returned 404, or the mirror no longer holds the row
	refreshInserted
	refreshPromoted
	refreshUpdated
	refreshUnchanged
)

// An ID stays deferred until its write commits or it is deliberately skipped.
// This also covers work the batch never started after cancellation.
type refreshResult map[int64]refreshOutcome

// retryableIDs preserves the input order, including work the batch could not start.
func retryableIDs[T any](result refreshResult, work []T, id func(T) int64) []T {
	var pending []T
	for _, item := range work {
		if result[id(item)] == refreshDeferred {
			pending = append(pending, item)
		}
	}
	return pending
}

type refreshFailures struct {
	count int
}

func (f *refreshFailures) stop(err error) bool {
	f.count++
	return f.count >= 20 || errors.Is(err, tmdb.ErrUnavailable) || errors.Is(err, tmdb.ErrNoKey)
}
