package frontend

import "context"

// CollectionReads is the bounded read surface for published collections.
type CollectionReads interface {
	PersonalCollectionList(context.Context, *Viewer, int) ([]Collection, bool, error)
	CollectionRead(context.Context, *Viewer, RatingKey, bool) (Collection, error)
	CollectionReadItems(context.Context, *Viewer, RatingKey, bool, int64, int, int) (CollectionCardPage, error)
}

// AuthoredCollectionPager pages stored collection members in membership order.
type AuthoredCollectionPager interface {
	AuthoredCollectionPage(context.Context, *User, RatingKey, int, int) (Collection, Page, bool, error)
}

// CollectionPreviews reads the leading titles of several shared collections for
// one row of cards, resolving their headers, titles and permissions together.
type CollectionPreviews interface {
	// CollectionPreviewTitles returns up to limit titles per collection, only
	// those the viewer may open. A collection without any is left out.
	CollectionPreviewTitles(ctx context.Context, viewer *Viewer, keys []RatingKey, limit int) (map[RatingKey][]Title, error)
}
