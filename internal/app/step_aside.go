package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/mediaservers"
)

// newStepAsideFor uses only the servers that apps on this surface can see.
func (a *App) newStepAsideFor(protocol core.Protocol) *experience.StepAside {
	if a == nil || (protocol != "plex" && !mediaservers.Supported(protocol)) {
		return nil
	}
	return experience.NewStepAside(experience.StepAsideOptions{
		IndexedShows: func() (map[core.RatingKey]struct{}, uint64) { return a.mediaServers.IndexedShows(protocol) },
		Held: func() experience.StepAsideHeld {
			if protocol == "plex" {
				return a.plexStepAsideHeld()
			}
			return a.mediaServers.Held(protocol)
		},
		Sessions: func() []*core.PlaySession {
			if a.playback == nil {
				return nil
			}
			return a.playback.OpenSessions()
		},
		EpisodeParents: func(ctx context.Context, key core.RatingKey) (core.RatingKey, core.RatingKey) {
			if a.catalog != nil {
				if episode, err := a.catalog.CachedGet(ctx, key); err == nil && episode != nil {
					season := episode.ParentKey
					if season == 0 && episode.ShowKey.TMDB() > 0 {
						season = core.SeasonKey(episode.ShowKey.TMDB(), episode.Season)
					}
					return season, episode.ShowKey
				}
			}
			return 0, 0
		},
	})
}

func (a *App) plexStepAsideHeld() core.StepAsideHeld {
	if a.plexServers == nil {
		return core.StepAsideHeld{}
	}
	snap := a.plexServers.Held()
	if snap.Empty() {
		return core.StepAsideHeld{}
	}
	return core.StepAsideHeld{Rev: snap.Rev, Movies: snap.Movies, Episodes: snap.Episodes, Shows: snap.ShowKeys,
		ShowCopies: snap.ShowCopies, EpisodeShows: snap.EpisodeShows}
}

// mediaServerFilter uses indexed membership with only the viewer's active playback
// keys as arguments, regardless of the connected servers' library sizes.
func (a *App) mediaServerFilter(ctx context.Context, f core.Filter, stepAside *experience.StepAside, protocol core.Protocol) core.Filter {
	if rev := a.mediaServers.IndexRevision(); rev != 0 && stepAside.Active() {
		f.StepAsideProtocol, f.StepAsideRevision = protocol, rev
		f.StepAsideSessionKeys = stepAside.ActiveSessionKeys(ctx)
	}
	return f
}
