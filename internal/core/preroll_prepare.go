package core

import (
	"context"
	"errors"
)

type prerollPreparationKey struct{}

func WithPrerollPreparation(ctx context.Context) context.Context {
	return context.WithValue(ctx, prerollPreparationKey{}, true)
}

func PrerollPreparation(ctx context.Context) bool {
	marked, _ := ctx.Value(prerollPreparationKey{}).(bool)
	return marked
}

// PrerollSourceFailed distinguishes a failed source from an acquisition
// or preparation that is still in progress.
func PrerollSourceFailed(err error) bool {
	if err == nil || errors.Is(err, ErrPreparing) || errors.Is(err, ErrPrepareSlow) ||
		errors.Is(err, ErrDownloadQueued) || errors.Is(err, ErrPlaybackSourceTimeout) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var pin *PinnedReleaseError
	return errors.As(err, &pin) || errors.Is(err, ErrVersionUnavailable) ||
		errors.Is(err, ErrNotAvailable) || errors.Is(err, ErrNotFound) ||
		errors.Is(err, ErrNotCached) || errors.Is(err, ErrSourceUnavailable) || errors.Is(err, ErrSourceChanged) ||
		errors.Is(err, ErrReleaseRejected) || errors.Is(err, ErrArticleMissing) || errors.Is(err, ErrArticleCorrupt) ||
		errors.Is(err, ErrArchiveUnstreamable) || errors.Is(err, ErrUnreleased)
}
