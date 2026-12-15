package core

import (
	"context"
	"slices"
)

// LiveRecoveryCodecs chooses targets supported by the live HLS encoder and player.
func (c ClientCaps) LiveRecoveryCodecs() (video, audio string) {
	videos := c.DeliveryVideoCodecs()
	for _, codec := range []string{"h264", "hevc"} {
		if len(videos) == 0 || slices.Contains(videos, codec) {
			video = codec
			break
		}
	}
	if len(c.TranscodeAudioCodecs) > 0 {
		c.AudioCodecs = c.TranscodeAudioCodecs
	}
	for _, codec := range []string{"aac", "ac3", "eac3"} {
		if len(c.AudioCodecs) == 0 || c.SupportsAudio(codec) {
			audio = codec
			break
		}
	}
	return video, audio
}

type liveAppKey struct{}

// WithLiveApp names the client app (frontend surface id such as "plex" or
// "jellyfin") a Live TV request is served to, so the owner's per-app channel
// visibility applies. Requests without an app (the owner console) see every
// channel; viewer access rules apply either way.
func WithLiveApp(ctx context.Context, app string) context.Context {
	return context.WithValue(ctx, liveAppKey{}, app)
}

// LiveApp returns the app WithLiveApp recorded, or "".
func LiveApp(ctx context.Context) string {
	app, _ := ctx.Value(liveAppKey{}).(string)
	return app
}

type liveHandoverKey struct{}

// WithLiveHandover marks a Live TV tune as a caller-coordinated handover
// (for example, a multiview tile upgrade or in-place replan). While set,
// live playout keeps the replaced tile session running until the caller stops
// it after the new stream is ready.
func WithLiveHandover(ctx context.Context) context.Context {
	return context.WithValue(ctx, liveHandoverKey{}, true)
}

// LiveHandover reports whether WithLiveHandover was set on ctx.
func LiveHandover(ctx context.Context) bool {
	v, _ := ctx.Value(liveHandoverKey{}).(bool)
	return v
}
