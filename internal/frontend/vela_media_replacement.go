package frontend

import (
	"context"
	"time"
)

type velaMediaReplacementKey struct{}

// WithVelaMediaReplacement lets the Vela plan publish a retired media
// generation's replacement before the player receives its reload response.
func WithVelaMediaReplacement(ctx context.Context, publish func(string, string, time.Duration, string)) context.Context {
	return context.WithValue(ctx, velaMediaReplacementKey{}, publish)
}

func PublishVelaMediaReplacement(ctx context.Context, generation, mediaPath string, origin time.Duration, fixedRung string) {
	if publish, ok := ctx.Value(velaMediaReplacementKey{}).(func(string, string, time.Duration, string)); ok {
		publish(generation, mediaPath, origin, fixedRung)
	}
}
