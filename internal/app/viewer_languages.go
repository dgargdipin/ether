package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// syncLanguages keeps auth_users.audio_languages and subtitle_languages
// aligned with the viewer's ordered lists in trackprefs (Audio & subtitles).
// Track selection and every protocol read the trackprefs lists; the account
// columns stay the same facts for callers that already load them from the
// user row (release language ranking, Plex accounts, failover).
func (a *App) syncLanguages(ctx context.Context, user int64, _, _ []string) error {
	if a.users == nil {
		return nil
	}
	return a.users.SyncTrackLanguages(context.WithoutCancel(ctx), user)
}

// withEffectiveLanguages applies the same saved language rules to picker
// ranking and playback admission. The account supplies unset language lists.
func (a *App) withEffectiveLanguages(ctx context.Context, v *core.Viewer) *core.Viewer {
	if v == nil || v.ID <= 0 || a.trackprefs == nil {
		return v
	}
	rules, err := a.trackprefs.GetRules(ctx, v.ID)
	if err != nil {
		return v
	}
	cp := *v
	if len(rules.AudioLanguages) > 0 {
		cp.AudioLanguages = rules.AudioLanguages
	}
	if len(rules.SubtitleLanguages) > 0 {
		cp.SubtitleLanguages = rules.SubtitleLanguages
	}
	cp.PreferOriginal = cp.PreferOriginal || rules.PreferOriginal
	return &cp
}
