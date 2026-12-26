package frontend

import "github.com/braedonsaunders/ether/internal/core"

type CollectionTabOrderSource = core.CollectionTabOrderSource

type CollectionOrderRequest = core.CollectionOrderRequest

const (
	CollectionOrderExisting     = core.CollectionOrderExisting
	CollectionOrderAlphabetical = core.CollectionOrderAlphabetical
	CollectionOrderNewest       = core.CollectionOrderNewest
	CollectionOrderUpdated      = core.CollectionOrderUpdated
	CollectionOrderSize         = core.CollectionOrderSize
)

var ConfiguredCollectionTabOrder = core.ConfiguredCollectionTabOrder

var WithCollectionOrder = core.WithCollectionOrder

var SortCollectionHeaders = core.SortCollectionHeaders

// WithPublishedAvailability makes browse reads use published availability.
var WithPublishedAvailability = core.WithPublishedAvailability

var PublishedAvailability = core.PublishedAvailability

// WithPublishedCollectionReads limits collection reads to published data.
var WithPublishedCollectionReads = core.WithPublishedCollectionReads
