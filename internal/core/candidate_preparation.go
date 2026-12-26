package core

import "context"

type candidatePreparationKey struct{}

// WithCandidateTitlePreparation installs a request-local batch for the
// surface policy applied to candidate pools before ranking.
func WithCandidateTitlePreparation(ctx context.Context, prepare func(context.Context, *User, []Title) context.Context) context.Context {
	return context.WithValue(ctx, candidatePreparationKey{}, prepare)
}

func CandidateTitlePreparation(ctx context.Context) func(context.Context, *User, []Title) context.Context {
	prepare, _ := ctx.Value(candidatePreparationKey{}).(func(context.Context, *User, []Title) context.Context)
	return prepare
}
