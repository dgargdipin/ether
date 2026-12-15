package app

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

type surfacePreferences struct {
	*identity.Preferences
	app *App
}

func (s surfacePreferences) UpdateWithSubtitles(ctx context.Context, viewer *frontend.Viewer, client, key string, home frontend.PreferenceUpdate, subtitle frontend.SubtitlePreferenceUpdate) error {
	if err := (surfaceTrackPreferences{app: s.app}).active(ctx, viewer); err != nil {
		return err
	}
	updateRules, err := s.app.trackprefs.PrepareViewerRulesUpdate(ctx, viewer.ID, func(rules *trackprefs.Rules, inherited trackprefs.Rules) {
		languages := rules.SubtitleLanguages
		if len(languages) == 0 {
			languages = inherited.SubtitleLanguages
		}
		prefs := frontend.TrackPreferences{SubtitleLanguages: languages, SubtitleMode: rules.SubtitleMode}
		subtitle(&prefs)
		rules.SubtitleLanguages = prefs.SubtitleLanguages
		rules.SubtitleMode = prefs.SubtitleMode
	})
	if err != nil {
		return err
	}
	var languagesChanged bool
	err = s.UpdateInTransaction(ctx, viewer, client, key, home, func(tx *sql.Tx) error {
		rules, err := updateRules(tx)
		if err != nil {
			return err
		}
		languagesChanged, err = s.app.users.UpdateViewerLanguagesInTransaction(ctx, tx, viewer.ID, rules.AudioLanguages, rules.SubtitleLanguages)
		return err
	})
	if err != nil {
		return err
	}
	s.app.trackprefs.ViewerRulesCommitted()
	if languagesChanged {
		s.app.users.ViewerLanguagesCommitted(ctx)
	}
	return nil
}

var _ frontend.PreferencesWithSubtitles = surfacePreferences{}
