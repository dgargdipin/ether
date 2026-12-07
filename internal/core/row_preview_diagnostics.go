package core

import "context"

// SkippedRowTitle explains why a preview candidate did not appear in its row.
type SkippedRowTitle struct {
	RatingKey       RatingKey `json:"ratingKey"`
	Title           string    `json:"title"`
	Reason          string    `json:"reason"`
	EarlierRowTitle string    `json:"earlierRowTitle,omitempty"`
	EarlierRowHubID string    `json:"earlierRowHubId,omitempty"`
}

type rowPreviewObserverKey struct{}

// RowPreviewObserver is installed only for an owner page preview.
type RowPreviewObserver func(hub string, title Title, reason, earlierHub string)

func WithRowPreviewObserver(ctx context.Context, observer RowPreviewObserver) context.Context {
	return context.WithValue(ctx, rowPreviewObserverKey{}, observer)
}

func ObserveSkippedRowTitles(ctx context.Context) RowPreviewObserver {
	observe, _ := ctx.Value(rowPreviewObserverKey{}).(RowPreviewObserver)
	return observe
}
