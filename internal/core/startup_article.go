package core

import "context"

type startupArticleKey struct{}

// WithStartupArticle marks a context whose article reads open a copy before
// play starts (the layout probe and the first read of a source). The Usenet
// fetcher can race unmetered providers with spare capacity after a refusal.
// Reads that are not needed to start a copy (read-ahead, cache fill,
// downloads, mid-play reads) must not carry it.
func WithStartupArticle(ctx context.Context) context.Context {
	if ctx.Value(startupArticleKey{}) == false || !startupArticleEligible(ctx) {
		return ctx
	}
	return context.WithValue(ctx, startupArticleKey{}, true)
}

// WithoutStartupArticle keeps an ordinary source open from enabling a
// startup race later, for example when preparing bytes for a download.
func WithoutStartupArticle(ctx context.Context) context.Context {
	return context.WithValue(ctx, startupArticleKey{}, false)
}

// IsStartupArticle reports whether ctx is eligible and was marked for startup.
func IsStartupArticle(ctx context.Context) bool {
	return ctx.Value(startupArticleKey{}) == true && startupArticleEligible(ctx)
}

func startupArticleEligible(ctx context.Context) bool {
	return !IsUnattendedMedia(ctx) && !IsUnattendedSearch(ctx) &&
		!IsBackgroundCheck(ctx) && !IsBackgroundAnalysis(ctx) && !IsUsenetCacheFill(ctx)
}
