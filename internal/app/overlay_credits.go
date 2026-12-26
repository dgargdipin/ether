package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

func (a *App) recordPlaybackCredits(played *core.PlaySession) {
	if played.Key.Kind() != core.KindMovie || a.overlays == nil || a.catalog == nil || a.playback == nil {
		return
	}
	live, ok := a.playback.Session(played.ID)
	if !ok || live.PreparedOnly {
		return
	}
	info := live.Info
	var release core.Release
	if live.Resolution != nil {
		release = live.Resolution.Release
	}
	a.markers.WarmPlayedCredits(played.Key, info, a.overlays.DetectsPlayedCredits,
		func(ctx context.Context) []core.StreamInfo {
			if a.subtitles == nil {
				return info.Streams
			}
			title, err := a.catalog.CachedTitle(ctx, played.Key)
			if err != nil || title == nil {
				return info.Streams
			}
			user, _ := (surfaceIdentity{users: a.users}).ActiveUser(ctx, played.UserID)
			return (subtitleSurface{app: a}).CachedReleaseSidecars(ctx, title, user, info, release)
		},
		func(ctx context.Context, scene string) {
			if err := a.catalog.RecordPlayedCreditsScene(ctx, played.Key, scene); err != nil {
				a.log.Warn("Could not save played credits scene", "key", played.Key, "error", err)
			}
		},
	)
}
