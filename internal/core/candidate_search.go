package core

import "context"

// CandidateSearchResult describes the evidence produced by a resolve attempt.
// A resolver that reports nothing leaves the search incomplete.
type CandidateSearchResult uint8

const (
	CandidateSearchIncomplete CandidateSearchResult = iota
	CandidateSearchFound
	CandidateSearchExhausted
)

type candidateSearchResultKey struct{}

// WithCandidateSearchResult observes the evidence from this resolve attempt.
// The resolver reports it synchronously before returning.
func WithCandidateSearchResult(ctx context.Context, report func(CandidateSearchResult)) context.Context {
	return context.WithValue(ctx, candidateSearchResultKey{}, report)
}

func ReportCandidateSearchResult(ctx context.Context, result CandidateSearchResult) {
	if report, ok := ctx.Value(candidateSearchResultKey{}).(func(CandidateSearchResult)); ok {
		report(result)
	}
}
