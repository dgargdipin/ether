package frontend

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

// SearchReadBudget leaves time in the one-second search target to render the response.
const SearchReadBudget = 850 * time.Millisecond

// SearchBudget bounds supplemental search reads only (descriptive,
// natural-language and static-collection lookups whose absence the keyword
// results already answer for). Local catalogue search must not run under
// it: an expired budget abandoned the catalogue read and the caller
// answered with an empty result instead of the real one.
func SearchBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, SearchReadBudget)
}

// StartSearchRead allows a source and its siblings to run concurrently.
// The buffered result lets a cancelled request leave independently.
func StartSearchRead[T any](ctx context.Context, run func(context.Context) T) <-chan T {
	out := make(chan T, 1)
	finish := perftrace.BeginBackgroundWork(ctx)
	go func() {
		// A callback can exit the goroutine without returning (runtime.Goexit).
		// Signal completion even then so a reader with no deadline can leave.
		defer close(out)
		defer finish()
		out <- run(ctx)
	}()
	return out
}

// ReadSearchResult reads an optional result, returning the zero value if the
// source did not deliver one.
func ReadSearchResult[T any](ctx context.Context, source <-chan T) T {
	result, _ := AwaitSearchRead(ctx, source)
	return result
}

// ErrIncompleteSearchRead marks a read that could not produce a usable result.
// A worker can wrap it with the cause when a required follow-up read fails.
var ErrIncompleteSearchRead = errors.New("search read ended without a result")

// IsIncompleteSearchRead reports whether a read ended before it could finish.
func IsIncompleteSearchRead(err error) bool {
	return errors.Is(err, ErrIncompleteSearchRead) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// AwaitSearchRead distinguishes an absent result from a completed empty one.
// Prefer a delivered result even when cancellation is observed at the same time.
func AwaitSearchRead[T any](ctx context.Context, source <-chan T) (T, error) {
	var result T
	var ok bool
	select {
	case result, ok = <-source:
	case <-ctx.Done():
		select {
		case result, ok = <-source:
		default:
		}
	}
	if ok {
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		core.SearchPendingFrom(ctx).Mark()
		return result, err
	}
	return result, ErrIncompleteSearchRead
}

type searchTitleCheckKey struct{}

// WithSearchTitleCheck supplies a supplemental title check before starting
// description work. The caller can share the completed plugin read with its
// normal result merger.
func WithSearchTitleCheck(ctx context.Context, check func(context.Context) bool) context.Context {
	return context.WithValue(ctx, searchTitleCheckKey{}, check)
}

func SearchSupplementNamesTitle(ctx context.Context) bool {
	check, _ := ctx.Value(searchTitleCheckKey{}).(func(context.Context) bool)
	return check != nil && check(ctx)
}

type searchViewKey struct{}

// WithSearchView selects a single published library for a ranked title read.
func WithSearchView(ctx context.Context, view string) context.Context {
	return context.WithValue(ctx, searchViewKey{}, view)
}

func SearchViewFrom(ctx context.Context) string {
	view, _ := ctx.Value(searchViewKey{}).(string)
	return view
}
