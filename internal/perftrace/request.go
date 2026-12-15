// Package perftrace carries optional request details from the dispatcher to the trace writer.
package perftrace

import "context"

type requestKey struct{}

// Request contains details set by the handler before it returns.
type Request struct {
	Route       string
	RenditionID string
}

func WithRequest(ctx context.Context, details *Request) context.Context {
	return context.WithValue(ctx, requestKey{}, details)
}

func FromContext(ctx context.Context) *Request {
	details, _ := ctx.Value(requestKey{}).(*Request)
	return details
}
