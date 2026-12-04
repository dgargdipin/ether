package core

import (
	"context"
	"sync/atomic"
)

// SearchGather is one logical title search, for the search-time cache-hint
// ask: the queries inside it (another episode numbering, season packs, an
// indexer fan-out) only add to it, its owner asks once when it completes,
// and it records whether part of the search is missing (an early Play
// start, another search's shared indexer answer). Its PrivateHashes record
// collects the private copies its queries saw.
type SearchGather struct {
	incomplete atomic.Bool
	private    *PrivateHashes
}

type searchGatherKey struct{}

// WithSearchGather returns ctx carrying a new gather, unless ctx already
// carries one: an inner query adds to its enclosing search's gather. owner
// reports a new gather; only its owner asks when the search completes. A
// new gather's PrivateHashes record is a child of ctx's.
func WithSearchGather(ctx context.Context) (_ context.Context, g *SearchGather, owner bool) {
	if g := SearchGatherFrom(ctx); g != nil {
		return ctx, g, false
	}
	ctx, private := WithPrivateHashes(ctx)
	g = &SearchGather{private: private}
	return context.WithValue(ctx, searchGatherKey{}, g), g, true
}

// SearchGatherFrom returns ctx's gather, or nil.
func SearchGatherFrom(ctx context.Context) *SearchGather {
	g, _ := ctx.Value(searchGatherKey{}).(*SearchGather)
	return g
}

// CarrySearchGather carries src's gather and PrivateHashes record into
// dst, for a search that runs on a context detached from its caller.
func CarrySearchGather(dst, src context.Context) context.Context {
	if g := SearchGatherFrom(src); g != nil {
		dst = context.WithValue(dst, searchGatherKey{}, g)
	}
	if p := PrivateHashesFrom(src); p != nil {
		dst = context.WithValue(dst, privateHashesKey{}, p)
	}
	return dst
}

// MarkIncomplete records that part of the search is missing. A nil gather
// ignores it.
func (g *SearchGather) MarkIncomplete() {
	if g != nil {
		g.incomplete.Store(true)
	}
}

// Incomplete reports whether part of the search is missing. A nil gather
// reports true: nothing was gathered.
func (g *SearchGather) Incomplete() bool { return g == nil || g.incomplete.Load() }

// PrivateHashes returns the hashes of the private copies the search saw.
func (g *SearchGather) PrivateHashes() []string {
	if g == nil {
		return nil
	}
	return g.private.Hashes()
}
