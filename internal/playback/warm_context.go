package playback

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// warmPreparationContext bounds speculative work until a Play flight takes
// responsibility for it. Promotion retains the same in-flight operations,
// bounded by that flight's deadline and cancellation, and clears the
// core.IsSpeculative mark. Shutdown always wins.
func warmPreparationContext(parent context.Context, budget time.Duration, foreground <-chan context.Context) (context.Context, context.CancelFunc) {
	return warmPreparationContextWithPromote(parent, budget, foreground, nil)
}

// warmPreparationContextWithPromote extends warmPreparationContext with a
// promoted signal that clears core.IsSpeculative without binding the warm-up's
// lifetime to a short metadata request (a later foreground Play may still take
// over via foreground).
func warmPreparationContextWithPromote(parent context.Context, budget time.Duration, foreground <-chan context.Context, promoted <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, promote := core.WithSpeculative(parent)
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		timer := time.NewTimer(budget)
		defer timer.Stop()
		defer cancel()
		adopt := func(live context.Context) {
			promote()
			select {
			case <-live.Done():
			case <-ctx.Done():
			}
		}
		for {
			select {
			case live := <-foreground:
				adopt(live)
				return
			case <-promoted:
				promote()
				promoted = nil
			case <-timer.C:
				// A Play already claiming the work owns its lifetime,
				// including when admission races the warm deadline.
				select {
				case live := <-foreground:
					adopt(live)
				default:
				}
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return ctx, cancel
}
