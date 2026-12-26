package core

import (
	"context"
	"time"
)

type nzbSegmentObserverKey struct{}

// WithNZBSegmentObserver lets a foreground Play observe the first few article
// IDs while its indexer response is arriving. Observations cannot admit media.
func WithNZBSegmentObserver(ctx context.Context, observe func(id string, postedAt time.Time, par2 bool)) context.Context {
	return context.WithValue(ctx, nzbSegmentObserverKey{}, observe)
}

func NZBSegmentObserver(ctx context.Context) func(string, time.Time, bool) {
	observe, _ := ctx.Value(nzbSegmentObserverKey{}).(func(string, time.Time, bool))
	return observe
}
