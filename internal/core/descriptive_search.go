package core

import (
	"context"
	"errors"
	"time"
)

// DescriptiveSearchBudget bounds the shared job, including agent fallback.
const DescriptiveSearchBudget = 2 * time.Minute

// ErrNothingDescribed is the Describe agent finding nothing a description
// could mean ("zxqvjk"): a description search answers it with no titles.
var ErrNothingDescribed = errors.New("the description names nothing to match")

// DescriptiveResult is an AI-generated collection search. Pending requests
// have no invented results. Partial results are provisional; clients keep polling
// and replace them with the final ready result.
type DescriptiveResult struct {
	Spec              *CollectionSpec
	State             string
	RetryAfterSeconds int
	Title             string
	Items             []Title
}

// DescriptiveSearcher reuses the collection builder and waits for AI when
// wait is explicit (protocol AI jobs and bounded descriptive searches).
type DescriptiveSearcher interface {
	DescriptiveSearchAvailable() bool
	DescribeSearch(context.Context, *User, string, bool) (DescriptiveResult, error)
}

// ScopedDescriptiveSearcher keeps bounded candidates and cached results
// specific to the selected library and media type.
type ScopedDescriptiveSearcher interface {
	DescriptiveSearcher
	DescribeScopedSearch(ctx context.Context, user *User, query string, wait bool, mediaType, scope string) (DescriptiveResult, error)
}

// DescriptiveSearchController is an optional extension of DescriptiveSearcher
// for warm-cache checks and cancelling jobs superseded by search-as-you-type.
type DescriptiveSearchController interface {
	DescriptiveSearcher
	DescribeCached(user *User, query string) bool
	CancelDescribeSearch(user *User, query string)
}

// WithDescribeSubscription gives a search a lifetime independent of the
// HTTP request that initiated it. The source calls complete when the job ends.
func WithDescribeSubscription(ctx, lifetime context.Context, complete func()) context.Context {
	return context.WithValue(ctx, describeSubscriptionKey{}, describeSubscription{lifetime, complete})
}

type describeSubscriptionKey struct{}

type describeSubscription struct {
	lifetime context.Context
	complete func()
}

func DescribeSubscriptionFrom(ctx context.Context) (context.Context, func()) {
	sub, _ := ctx.Value(describeSubscriptionKey{}).(describeSubscription)
	return sub.lifetime, sub.complete
}

// DescriptiveCatalog evaluates a generated spec locally, without gathering a
// library-sized in-memory collection or fetching external lists.
type DescriptiveCatalog interface {
	DescribeCandidates(context.Context, CollectionSpec, int) ([]Title, error)
}

// WithDescribeProgress observes bounded candidates from the existing Describe
// tools. The callback must be safe for concurrent read-only tool executions.
func WithDescribeProgress(ctx context.Context, publish func(*CollectionSpec, []Title)) context.Context {
	return context.WithValue(ctx, describeProgressKey{}, publish)
}

type describeProgressKey struct{}

// PublishDescribeProgress is a no-op outside an active headless search job.
func PublishDescribeProgress(ctx context.Context, spec *CollectionSpec, items []Title) {
	if publish, ok := ctx.Value(describeProgressKey{}).(func(*CollectionSpec, []Title)); ok && publish != nil && len(items) > 0 {
		publish(spec, items)
	}
}

type describeStageKey struct{}

// WithDescribeStage reports live collection evaluation stages to the console.
func WithDescribeStage(ctx context.Context, report func(string)) context.Context {
	return context.WithValue(ctx, describeStageKey{}, report)
}

func ReportDescribeStage(ctx context.Context, stage string) {
	if report, ok := ctx.Value(describeStageKey{}).(func(string)); ok {
		report(stage)
	}
}

type searchClientKey struct{}

// WithSearchClient attaches the client/device identifier for per-client
// search-as-you-type single-flight cancellation.
func WithSearchClient(ctx context.Context, clientID string) context.Context {
	if clientID == "" {
		return ctx
	}
	return context.WithValue(ctx, searchClientKey{}, clientID)
}

// SearchClientFrom returns the client/device identifier attached by WithSearchClient.
func SearchClientFrom(ctx context.Context) string {
	id, _ := ctx.Value(searchClientKey{}).(string)
	return id
}
