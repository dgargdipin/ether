package core

import (
	"context"
	"slices"
	"sync"
)

type searchOffersKey struct{}
type searchOfferWorkKey struct{}

// SearchOffer describes one optional source discovered by a local search.
type SearchOffer struct {
	ID, Kind, Label string
	Library         LibraryID // owning library for a plugin offer
	Find            func(context.Context) ([]Title, error)
}

type SearchOffers struct {
	mu     sync.Mutex
	offers []SearchOffer
}

func WithSearchOffers(ctx context.Context) (context.Context, *SearchOffers) {
	o := &SearchOffers{}
	return context.WithValue(ctx, searchOffersKey{}, o), o
}

func CollectSearchOffer(ctx context.Context, offer SearchOffer) {
	if o, ok := ctx.Value(searchOffersKey{}).(*SearchOffers); ok {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.offers = append(o.offers, offer)
	}
}

func WantsSearchOffers(ctx context.Context) bool {
	return ctx.Value(searchOffersKey{}) != nil
}

func (o *SearchOffers) Offers() []SearchOffer {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.offers)
}

// WithSearchOfferWork marks a cancellable supplemental worker. Plugin calls
// may wait within this worker's job deadline.
func WithSearchOfferWork(ctx context.Context) context.Context {
	return context.WithValue(ctx, searchOfferWorkKey{}, true)
}

func SearchOfferWork(ctx context.Context) bool {
	v, _ := ctx.Value(searchOfferWorkKey{}).(bool)
	return v
}
