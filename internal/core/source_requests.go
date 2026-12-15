package core

import (
	"context"
	"sync/atomic"
)

// SourceRequests counts how a search's per-source queries were answered:
// by joining another search's request for the same query while it was in
// flight, by reusing a fresh answer another search's request completed
// moments ago, or by a request of the search's own.
type SourceRequests struct {
	joined, reused, own atomic.Int64
}

type sourceRequestsKey struct{}

// WithSourceRequests returns ctx counting its per-source requests. An inner
// search adds to its enclosing search's count.
func WithSourceRequests(ctx context.Context) (context.Context, *SourceRequests) {
	if r, ok := ctx.Value(sourceRequestsKey{}).(*SourceRequests); ok && r != nil {
		return ctx, r
	}
	r := &SourceRequests{}
	return context.WithValue(ctx, sourceRequestsKey{}, r), r
}

func sourceRequestsFrom(ctx context.Context) *SourceRequests {
	r, _ := ctx.Value(sourceRequestsKey{}).(*SourceRequests)
	return r
}

// NoteSourceJoined records a query answered by another search's request
// that was in flight.
func NoteSourceJoined(ctx context.Context) {
	if r := sourceRequestsFrom(ctx); r != nil {
		r.joined.Add(1)
	}
}

// NoteSourceReused records a query answered by another search's fresh
// request that had just completed.
func NoteSourceReused(ctx context.Context) {
	if r := sourceRequestsFrom(ctx); r != nil {
		r.reused.Add(1)
	}
}

// NoteSourceOwn records a query the search sent itself.
func NoteSourceOwn(ctx context.Context) {
	if r := sourceRequestsFrom(ctx); r != nil {
		r.own.Add(1)
	}
}

// Joined, Reused and Own report the counts. A nil record reports zero.
func (r *SourceRequests) Joined() int64 {
	if r == nil {
		return 0
	}
	return r.joined.Load()
}

func (r *SourceRequests) Reused() int64 {
	if r == nil {
		return 0
	}
	return r.reused.Load()
}

func (r *SourceRequests) Own() int64 {
	if r == nil {
		return 0
	}
	return r.own.Load()
}

type ownSourceRequestsKey struct{}

// WithOwnSourceRequests marks a search that must ask every source itself:
// it neither joins another search's request nor reuses another search's
// recent answer. A retry after failed sources, or a title whose search the
// owner forgot, wants answers no other search produced.
func WithOwnSourceRequests(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownSourceRequestsKey{}, true)
}

// OwnSourceRequests reports WithOwnSourceRequests.
func OwnSourceRequests(ctx context.Context) bool {
	return ctx.Value(ownSourceRequestsKey{}) != nil
}

// CarryOwnSourceRequests carries src's WithOwnSourceRequests mark into dst,
// for a search that runs on a context detached from its caller.
func CarryOwnSourceRequests(dst, src context.Context) context.Context {
	if OwnSourceRequests(src) {
		return WithOwnSourceRequests(dst)
	}
	return dst
}
