package core

import (
	"cmp"
	"context"
	"slices"
	"strings"
)

type CollectionTabOrder string

const (
	CollectionOrderAlphabetical CollectionTabOrder = "alphabetical"
	CollectionOrderNewest       CollectionTabOrder = "newest"
	CollectionOrderUpdated      CollectionTabOrder = "updated"
	CollectionOrderSize         CollectionTabOrder = "size"
	CollectionOrderCustom       CollectionTabOrder = "custom"
	CollectionOrderExisting     CollectionTabOrder = "existing"
)

func (m CollectionTabOrder) Valid() bool {
	switch m {
	case CollectionOrderAlphabetical, CollectionOrderNewest, CollectionOrderUpdated, CollectionOrderSize, CollectionOrderCustom, CollectionOrderExisting:
		return true
	}
	return false
}

// CollectionTabOrderSource reads the server default for collection tabs.
type CollectionTabOrderSource interface {
	CollectionTabOrder(context.Context) (CollectionTabOrder, error)
}

// CollectionTabStateSource reads the order and its revision together.
type CollectionTabStateSource interface {
	CollectionTabState(context.Context) (CollectionTabOrder, string, error)
}

// ConfiguredCollectionTabOrder returns the owner order when it replaces the
// client's sort. Existing order leaves protocol-specific sorting available.
func ConfiguredCollectionTabOrder(ctx context.Context, source any) (CollectionTabOrder, error) {
	if source, ok := source.(CollectionTabOrderSource); ok {
		mode, err := source.CollectionTabOrder(ctx)
		if err != nil || mode.Valid() && mode != CollectionOrderExisting {
			return mode, err
		}
	}
	return "", nil
}

type CollectionOrderRequest struct {
	Mode    CollectionTabOrder
	Reverse bool
}

// SQL uses the stored server-wide values, so filtering a library or a
// viewer's visible members never changes the relative order of collections.
func (o CollectionOrderRequest) SQL(sortTitle string) string {
	desc, asc := " DESC", " ASC"
	if o.Reverse {
		desc, asc = asc, desc
	}
	switch o.Mode {
	case CollectionOrderAlphabetical:
		return " ORDER BY " + sortTitle + asc + ",id"
	case CollectionOrderNewest:
		return " ORDER BY created_at" + desc + ",id" + desc
	case CollectionOrderUpdated:
		return " ORDER BY CASE WHEN changed_at>updated_at THEN changed_at ELSE updated_at END" + desc + ",id" + desc
	case CollectionOrderSize:
		return " ORDER BY item_count" + desc + ",id"
	case CollectionOrderCustom:
		return " ORDER BY app_position,created_at,id"
	default:
		return " ORDER BY builtin DESC,browse_anchor,browse_rank,id"
	}
}

// CollectionListOptions carry the shared query's title predicate and display
// needs to the stored collection reader.
type CollectionListOptions struct {
	MatchTitle func(string) bool
	CountOnly  bool
	ExistsOnly bool
	// MemberPresenceOnly allows a positive member count to be represented by 1.
	MemberPresenceOnly bool
	// ServerOnly lists server-wide collections only. Profile-owned ones
	// are left out before their headers (and members) are read.
	ServerOnly bool
}

type collectionListOptionsKey struct{}

func WithCollectionListOptions(ctx context.Context, options CollectionListOptions) context.Context {
	return context.WithValue(ctx, collectionListOptionsKey{}, options)
}

func RequestedCollectionListOptions(ctx context.Context) CollectionListOptions {
	options, _ := ctx.Value(collectionListOptionsKey{}).(CollectionListOptions)
	return options
}

// WithPublishedCollectionReads keeps a collection request on saved membership.
func WithPublishedCollectionReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, publishedCollectionReadsKey{}, true)
}

type publishedCollectionReadsKey struct{}

func PublishedCollectionReads(ctx context.Context) bool {
	published, _ := ctx.Value(publishedCollectionReadsKey{}).(bool)
	return published
}

type collectionOrderKey struct{}

func WithCollectionOrder(ctx context.Context, order CollectionOrderRequest) context.Context {
	return context.WithValue(ctx, collectionOrderKey{}, order)
}

func RequestedCollectionOrder(ctx context.Context) CollectionOrderRequest {
	order, _ := ctx.Value(collectionOrderKey{}).(CollectionOrderRequest)
	return order
}

func (c Collection) EffectiveSortTitle() string {
	if c.SortTitle != "" {
		return c.SortTitle
	}
	return c.Title
}

// SortCollectionHeaders applies a client's requested order across saved
// collections and derived entries, before the caller constructs its page.
func SortCollectionHeaders(cols []Collection, order CollectionOrderRequest) {
	slices.SortStableFunc(cols, func(a, b Collection) int {
		var diff int
		switch order.Mode {
		case CollectionOrderAlphabetical:
			diff = strings.Compare(strings.ToLower(a.EffectiveSortTitle()), strings.ToLower(b.EffectiveSortTitle()))
		case CollectionOrderNewest:
			diff = b.CreatedAt.Compare(a.CreatedAt)
		case CollectionOrderUpdated:
			diff = b.UpdatedAt.Compare(a.UpdatedAt)
		case CollectionOrderSize:
			diff = cmp.Compare(b.ChildCount, a.ChildCount)
		default:
			return 0
		}
		if order.Reverse {
			diff = -diff
		}
		return diff
	})
}
