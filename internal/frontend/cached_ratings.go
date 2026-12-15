package frontend

import "context"

// RatingScore preserves a stored provider's native scale. Missing values are
// omitted; State is supplied only when the provider's score determines it.
type RatingScore struct {
	Source string  `json:"source"`
	Kind   string  `json:"kind"`
	Value  float64 `json:"value"`
	Scale  float64 `json:"scale"`
	State  string  `json:"state,omitempty"`
	Votes  int64   `json:"votes,omitempty"`
}

// CachedRatings returns only already-cached scores. Implementations may queue a
// bounded background lookup for an explicit detail miss, but never wait for
// a provider on the client request path. Callers pass only titles already
// authorized for the viewer.
type CachedRatings interface {
	PageCachedRatings(ctx context.Context, viewer *Viewer, titles []Title, detail bool) map[RatingKey][]RatingScore
}
