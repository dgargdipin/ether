package frontend

import (
	"context"
	"net/http"
)

// WatchOrderSuccessors is an optional Experience capability. A handled lookup
// with a nil title ends the curated sequence at this item.
type WatchOrderSuccessors interface {
	WatchOrderNext(context.Context, *Viewer, RatingKey, bool) (*Title, bool)
}

// MixedNextUp is opt-in because older players assume every answer is an episode.
func MixedNextUp(r *http.Request) bool {
	return r.URL.Query().Get("watchOrderNextUp") == "1"
}

func WatchOrderNext(ctx context.Context, exp any, viewer *Viewer, from RatingKey, mixed bool) (*Title, bool) {
	if source, ok := exp.(WatchOrderSuccessors); ok {
		return source.WatchOrderNext(ctx, viewer, from, mixed)
	}
	return nil, false
}
