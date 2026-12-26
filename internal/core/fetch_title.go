package core

import "context"

type fetchTitleKey struct{}

type fetchTitle struct{ title, show RatingKey }

// WithFetchTitle names the title (and, for an episode, its show) that NZB
// downloads made under ctx are for, so the download record can name them.
func WithFetchTitle(ctx context.Context, t *Title) context.Context {
	if t == nil {
		return ctx
	}
	return context.WithValue(ctx, fetchTitleKey{}, fetchTitle{t.Key, t.EpisodeShowKey()})
}

// FetchTitle returns the title and show keys from WithFetchTitle, or zero.
func FetchTitle(ctx context.Context) (title, show RatingKey) {
	f, _ := ctx.Value(fetchTitleKey{}).(fetchTitle)
	return f.title, f.show
}
