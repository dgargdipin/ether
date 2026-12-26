package core

import "context"

type readRequestKey struct{}

// WithReadRequest marks a GET or HEAD. Opening a screen never writes: work
// that would store something computes the answer read-only and hands the
// write to a detached background turn.
func WithReadRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, readRequestKey{}, true)
}

// ReadRequest reports whether ctx belongs to a GET or HEAD.
func ReadRequest(ctx context.Context) bool {
	read, _ := ctx.Value(readRequestKey{}).(bool)
	return read
}
