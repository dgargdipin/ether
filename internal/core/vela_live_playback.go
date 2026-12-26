package core

import (
	"context"
	"time"
)

// VelaLivePlayback carries Vela player state independently of live tuner
// liveness and accounting. Direct Catch-Up and Go Live also supply the public
// Vela identity because those tunes do not have a normal broker binding.
type VelaLivePlayback struct {
	SessionID  string
	DeviceID   string
	Channel    *LiveChannel
	State      string
	Position   time.Duration
	Sequence   uint64
	LastAction time.Time
}

type velaLivePlaybackKey struct{}

func WithVelaLivePlayback(ctx context.Context, observation VelaLivePlayback) context.Context {
	return context.WithValue(ctx, velaLivePlaybackKey{}, observation)
}

func ObservedVelaLivePlayback(ctx context.Context) (VelaLivePlayback, bool) {
	observation, ok := ctx.Value(velaLivePlaybackKey{}).(VelaLivePlayback)
	return observation, ok
}
