package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

type VelaLivePlayback = core.VelaLivePlayback

func WithVelaLivePlayback(ctx context.Context, observation VelaLivePlayback) context.Context {
	return core.WithVelaLivePlayback(ctx, observation)
}
