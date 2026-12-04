package frontend

import "context"

// CollectionReads is the bounded read surface for published collections.
type CollectionReads interface {
	PersonalCollectionList(context.Context, *Viewer, int) ([]Collection, bool, error)
	CollectionRead(context.Context, *Viewer, RatingKey, bool) (Collection, error)
	CollectionReadItems(context.Context, *Viewer, RatingKey, bool, int64, int, int) (CollectionCardPage, error)
}
