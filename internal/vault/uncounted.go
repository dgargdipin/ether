package vault

import "context"

type uncountedReadKey struct{}

// WithUncountedRead marks reads that are not uses of a stored copy (the
// owner's check of it): they leave its use count, its grabs-avoided count
// and its last use alone.
func WithUncountedRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, uncountedReadKey{}, true)
}

// IsUncountedRead reports a read made under WithUncountedRead.
func IsUncountedRead(ctx context.Context) bool {
	v, _ := ctx.Value(uncountedReadKey{}).(bool)
	return v
}
