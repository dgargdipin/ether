package core

import (
	"context"
	"time"
)

type movieResumeCutoffKey struct{}

// WithMovieResumeCutoff keeps undated movie resumes and leaves series history
// eligible, while allowing a client to omit older dated movie resumes in SQL.
func WithMovieResumeCutoff(ctx context.Context, since time.Time) context.Context {
	return context.WithValue(ctx, movieResumeCutoffKey{}, since)
}

func MovieResumeCutoff(ctx context.Context) time.Time {
	since, _ := ctx.Value(movieResumeCutoffKey{}).(time.Time)
	return since
}
