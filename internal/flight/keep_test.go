package flight

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepFlightLanes(t *testing.T) {
	for _, mode := range []string{"owned", "detached", "capacity"} {
		for _, tc := range []struct {
			name     string
			mark     func(context.Context) context.Context
			separate bool
		}{
			{"ordinary", context.WithoutCancel, false},
			{"play-hint", func(ctx context.Context) context.Context { return core.WithExplicitPlay(core.WithKeptBackground(ctx)) }, false},
			{"keep", core.WithKeptBackground, true},
			{"keep-add", core.WithKeepAdd, true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var g Group[string, int]
					call := g.Do
					switch mode {
					case "detached":
						call = g.DoDetached
					case "capacity":
						call = func(ctx context.Context, k string, fn func(context.Context) (int, error)) (int, error) {
							return g.DoDetachedLimit(ctx, k, 1, fn)
						}
					}
					release := make(chan struct{})
					go func() {
						_, _ = call(tc.mark(t.Context()), "k", func(context.Context) (int, error) { <-release; return 1, nil })
					}()
					synctest.Wait()
					if g.Len() != 1 {
						t.Error("in-flight work missing from diagnostics")
					}
					play := core.WithExplicitPlay(t.Context())
					done := false
					var got int
					go func() { got, _ = call(play, "k", func(context.Context) (int, error) { return 2, nil }); done = true }()
					synctest.Wait()
					if done != tc.separate || g.Has("k") == tc.separate {
						t.Error("unexpected flight visibility or wait")
					}
					if mode == "capacity" {
						_, err := call(play, "other", func(context.Context) (int, error) { return 3, nil })
						if (err == nil) != tc.separate {
							t.Errorf("shared capacity: %v", err)
						}
					}
					close(release)
					synctest.Wait()
					if tc.separate && got != 2 || !tc.separate && got != 1 {
						t.Errorf("answer %d", got)
					}
				})
			})
		}
	}
}
