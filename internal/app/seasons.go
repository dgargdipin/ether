package app

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// hasSeasons reports whether any enabled plugin contributes seasonal occasions.
func (a *App) hasSeasons(ctx context.Context) bool {
	return a.pluginsRT != nil && a.pluginsRT.mgr != nil && a.pluginsRT.mgr.HasSeasonPlugins(ctx)
}

// seasonFor returns the seasonal occasion a surface shows for a viewer
// (0 for server-wide surfaces), or nil.
func (a *App) seasonFor(ctx context.Context, viewerID int64, surface string) any {
	if a.pluginsRT == nil || a.pluginsRT.mgr == nil {
		return nil
	}
	if s := a.pluginsRT.mgr.ActiveSeason(ctx, viewerID, surface); s != nil {
		return s
	}
	return nil
}

// serverInstallDate is when the owner account was created: the day this
// server was set up. Zero before setup.
func (a *App) serverInstallDate(ctx context.Context) time.Time {
	if a.users == nil {
		return time.Time{}
	}
	owner, err := a.users.Owner(ctx)
	if err != nil || owner == nil {
		return time.Time{}
	}
	return owner.CreatedAt
}

// frontendSeason adapts the plugin season engine to frontend.Host.
func (a *App) frontendSeason(ctx context.Context, viewerID int64, surface string) *frontend.Season {
	if a.pluginsRT == nil || a.pluginsRT.mgr == nil {
		return nil
	}
	s := a.pluginsRT.mgr.ActiveSeason(ctx, viewerID, surface)
	if s == nil {
		return nil
	}
	return &frontend.Season{ID: s.ID, Name: s.Name, Accent: s.Accent, CSS: s.CSS, Greeting: s.Greeting, Key: s.Key}
}

// seasonPrefs is a viewer's own seasonal theme choice and the occasions
// they may switch off.
func (a *App) seasonPrefs(ctx context.Context, viewerID int64) (admin.SeasonPrefs, any, error) {
	if a.pluginsRT == nil || a.pluginsRT.mgr == nil {
		return admin.SeasonPrefs{Off: []string{}}, []plugins.SeasonChoice{}, nil
	}
	p, err := a.pluginsRT.mgr.SeasonPrefs(ctx, viewerID)
	if err != nil {
		return admin.SeasonPrefs{Off: []string{}}, nil, err
	}
	return admin.SeasonPrefs{AllOff: p.AllOff, Off: p.Off}, a.pluginsRT.mgr.SeasonChoices(ctx, viewerID), nil
}

func (a *App) saveSeasonPrefs(ctx context.Context, viewerID int64, prefs admin.SeasonPrefs) (admin.SeasonPrefs, error) {
	if a.pluginsRT == nil || a.pluginsRT.mgr == nil {
		return prefs, errors.New("plugins are not running")
	}
	p, err := a.pluginsRT.mgr.SetSeasonPrefs(ctx, viewerID, plugins.SeasonPrefs{AllOff: prefs.AllOff, Off: prefs.Off})
	return admin.SeasonPrefs{AllOff: p.AllOff, Off: p.Off}, err
}
