// Package reqmemo retains the shared request-memo API. Host readers and
// protocol adapters use the same context key and bounded memo instance.
package reqmemo

import (
	"context"
	"net/http"

	kit "github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

func With(ctx context.Context) context.Context { return kit.With(ctx) }
func Active(ctx context.Context) bool          { return kit.Active(ctx) }
func PageSnapshot(ctx context.Context) bool    { return kit.PageSnapshot(ctx) }
func WithPageSnapshot(ctx context.Context) context.Context {
	return kit.WithPageSnapshot(ctx)
}
func Lookup[T any](ctx context.Context, key string) (T, bool) {
	return kit.Lookup[T](ctx, key)
}
func Do[T any](ctx context.Context, key string, load func() (T, error)) (T, error) {
	return kit.Do(ctx, key, load)
}
func Snapshot[T any](ctx context.Context, key string, load func() (T, error)) (T, error) {
	return kit.Snapshot(ctx, key, load)
}
func Forget(ctx context.Context, key string)          { kit.Forget(ctx, key) }
func ForgetSnapshot(ctx context.Context, key string)  { kit.ForgetSnapshot(ctx, key) }
func ForgetPrefix(ctx context.Context, prefix string) { kit.ForgetPrefix(ctx, prefix) }
func Detach(ctx context.Context) context.Context      { return kit.Detach(ctx) }
func Writer(ctx context.Context, w http.ResponseWriter) http.ResponseWriter {
	return kit.Writer(ctx, w)
}
func End(ctx context.Context) { kit.End(ctx) }
