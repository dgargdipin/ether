// Package perftrace carries optional request details from the dispatcher to the trace writer.
package perftrace

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/lifecycle"
)

type requestKey struct{}
type intentionalWaitKey struct{}
type backgroundWorkKey struct{}
type cacheHitKey struct{}

// WithCacheHitTracking observes a request that serves a cached response or
// Home snapshot. It does not change the response sent to the client.
func WithCacheHitTracking(ctx context.Context) (context.Context, *atomic.Bool) {
	hit := &atomic.Bool{}
	return context.WithValue(ctx, cacheHitKey{}, hit), hit
}

func CacheHit(ctx context.Context) {
	if hit, ok := ctx.Value(cacheHitKey{}).(*atomic.Bool); ok {
		hit.Store(true)
	}
}

func WithBackgroundWork(ctx context.Context, work *lifecycle.Activity) context.Context {
	return context.WithValue(ctx, backgroundWorkKey{}, work)
}

// CarryBackgroundWork lets a detached worker register follow-up work with
// the initiating measurement while keeping the worker's own lifetime.
func CarryBackgroundWork(ctx, request context.Context) context.Context {
	if request == nil {
		return ctx
	}
	if work, ok := request.Value(backgroundWorkKey{}).(*lifecycle.Activity); ok {
		return WithBackgroundWork(ctx, work)
	}
	return ctx
}

// BeginBackgroundWork lets a measurement join work that can outlive the
// response while still using the request's database accounting.
func BeginBackgroundWork(ctx context.Context) func() {
	if work, ok := ctx.Value(backgroundWorkKey{}).(*lifecycle.Activity); ok {
		work.Add()
		return work.Done
	}
	return func() {}
}

// Request contains details set by the handler before it returns.
type Request struct {
	Route           string
	Registration    string
	RenditionID     string
	IntentionalWait time.Duration
}

func WithRequest(ctx context.Context, details *Request) context.Context {
	return context.WithValue(ctx, requestKey{}, details)
}

func FromContext(ctx context.Context) *Request {
	details, _ := ctx.Value(requestKey{}).(*Request)
	return details
}

// WithIntentionalWaits lets a long-poll handler mark just the time spent
// waiting for a notification, while keeping its ordinary work on the budget.
func WithIntentionalWaits(ctx context.Context) context.Context {
	if request := FromContext(ctx); request != nil {
		return context.WithValue(ctx, intentionalWaitKey{}, request)
	}
	return ctx
}

// StartIntentionalWait measures a blocking wait on the request goroutine.
func StartIntentionalWait(ctx context.Context) func() {
	if request, ok := ctx.Value(intentionalWaitKey{}).(*Request); ok {
		start := time.Now()
		return func() { request.IntentionalWait += time.Since(start) }
	}
	return func() {}
}

// Route records the registration chosen by the serving router.
func Route(r *http.Request, method, pattern string) {
	if request := FromContext(r.Context()); request != nil {
		request.Registration = method + " " + pattern
	}
}
