package core

import (
	"context"
	"time"
)

type postedAtKey struct{}

// WithPostedAt tells the Usenet fetcher when the articles requested with
// ctx were posted (the NZB date), so it can ask providers whose learned
// retention covers that age first. A zero time returns ctx unchanged.
func WithPostedAt(ctx context.Context, t time.Time) context.Context {
	if t.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, postedAtKey{}, t)
}

// PostedAtFrom returns the post date for ctx's articles: the one attached by
// WithPostedAt, else the one of the attached ProviderMissHint, else zero.
func PostedAtFrom(ctx context.Context) time.Time {
	if t, ok := ctx.Value(postedAtKey{}).(time.Time); ok {
		return t
	}
	if h := ProviderMissHintFrom(ctx); h != nil {
		return h.PostedAt()
	}
	return time.Time{}
}
