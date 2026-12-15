package core

import "context"

// DirectSeekSpan maps a direct-play byte offset to a warm range in the
// source's coordinates. A zero range means no container index is available.
type DirectSeekSpan func(offset int64) (lo, hi int64)

// DirectSeekRead describes a direct-play response in source coordinates.
type DirectSeekRead struct {
	Span   DirectSeekSpan
	Length int64
}

type directSeekReadKey struct{}

func WithDirectSeekRead(ctx context.Context, read DirectSeekRead) context.Context {
	return context.WithValue(ctx, directSeekReadKey{}, read)
}

func DirectSeekReadFrom(ctx context.Context) DirectSeekRead {
	read, _ := ctx.Value(directSeekReadKey{}).(DirectSeekRead)
	return read
}
