package sessions

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

func clearSDRViewport(opts *core.DecideOptions) {
	opts.SDRViewportMaxWidth = 0
	opts.SDRViewportMaxHeight = 0
}

// A saved source can be reopened directly or reused from an explicit pick.
// In either case the resolution can predate the remembered choice.
func (b *Broker) clearRememberedSDRViewport(ctx context.Context, opts *core.DecideOptions, res *core.Resolution, title *core.Title, userID int64) {
	if opts.SDRViewportMaxWidth < 2 || opts.SDRViewportMaxHeight < 2 || res == nil {
		return
	}
	remembered := res.Release.RememberedVersion
	if choices, ok := b.deps.Playback.(interface {
		RememberedVersionMatches(context.Context, int64, *core.Title, core.Release) bool
	}); ok {
		remembered = choices.RememberedVersionMatches(ctx, userID, title, res.Release)
	}
	if remembered {
		clearSDRViewport(opts)
	}
}
