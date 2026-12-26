package availability

import (
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// discoverySnapshot owns the inputs for one discovery operation, including its
// nested episode and retained-release reads. It is never cached across calls.
// Config must return an isolated value (as config.Store.Get does). Keep background
// admission on its live settings path so owner pauses still take effect promptly.
type discoverySnapshot struct {
	showUpcomingMovies bool
	now                time.Time
	episodeGateCutoff  time.Time
	availability       config.Availability
	policy             string
	checkScopes        checkScopes
	gatePolicy         string
	sources            sourceSnapshot
	usenet, torrent    bool
	movieFeed, tvFeed  bool
}

func (s *Service) discoverySnapshot() discoverySnapshot {
	c := s.cfg()
	mode := s.feedUpgradeState()
	var feeds []core.ReleaseFeed
	if s.d.Feeds != nil {
		feeds = slices.Clone(s.feedsForUpgradeState(mode))
		for i := range feeds {
			feeds[i].Categories = slices.Clone(feeds[i].Categories)
			feeds[i].MediaTypes = slices.Clone(feeds[i].MediaTypes)
		}
	}
	a := c.Availability
	a.IndexerIDs = slices.Clone(a.IndexerIDs)
	settings := s.policyForConfig(c, mode)
	usenet := settingsUsable(c, "")
	torrent := settingsUsable(c, core.ProtocolTorrent)
	movieFeed, tvFeed := feedCoverage(feeds)
	gatePolicy := gatePolicyForUpgrade(settings, usenet, torrent, feeds, a.IndexerIDs, mode)
	policy := gatePolicy
	if mode != FeedUpgradeComplete {
		policy = settings
	}
	return discoverySnapshot{
		showUpcomingMovies: c.Catalog.ShowUpcomingMovies,
		now:                s.now(),
		episodeGateCutoff:  s.episodeGateCutoff,
		availability:       a,
		policy:             policy,
		checkScopes:        releaseCheckScopes(c),
		gatePolicy:         gatePolicy,
		sources:            snapshotSources(feeds),
		usenet:             usenet,
		torrent:            torrent,
		movieFeed:          movieFeed,
		tvFeed:             tvFeed,
	}
}

// Base the fallback on capability. An existing feed can be paused or
// temporarily unable to verify releases while its evidence gate stays active.
func feedCoverage(feeds []core.ReleaseFeed) (movies, tv bool) {
	for _, f := range feeds {
		if !f.Supported {
			continue
		}
		switch {
		case len(f.MediaTypes) > 0:
			movies = movies || slices.Contains(f.MediaTypes, core.TypeMovie)
			tv = tv || slices.Contains(f.MediaTypes, core.TypeEpisode)
		case len(f.Categories) == 0:
			return true, true
		default:
			for _, category := range f.Categories {
				movies = movies || category/1000 == 2
				tv = tv || category/1000 == 5
			}
		}
	}
	return movies, tv
}

func (input discoverySnapshot) usesReleaseDate(kind core.MediaType) bool {
	switch kind {
	case core.TypeMovie:
		return input.availability.ModeFor(hiddenMovies) == config.ModePlayable &&
			!input.availability.DisableMovieEvidenceGate && !input.movieFeed
	case core.TypeEpisode:
		return input.availability.ModeFor(hiddenShows) == config.ModePlayable && !input.tvFeed
	}
	return false
}

func (input discoverySnapshot) usable(protocol string) bool {
	switch protocol {
	case core.ProtocolTorrent:
		return input.torrent
	case core.ProtocolHTTP, "direct":
		return true
	case "", "usenet":
		return input.usenet
	default:
		return false
	}
}

func (input discoverySnapshot) retentionCutoff() time.Time {
	return input.now.Add(-367 * 24 * time.Hour)
}

func (input discoverySnapshot) upcomingMovie(t core.Title) bool {
	return input.showUpcomingMovies && t.Type == core.TypeMovie && t.IsFutureRelease(input.now)
}

// sourceSnapshot resolves configured origins first and legacy aliases only when
// unique. Source registration and recent-feed support are separate capabilities.
type sourceSnapshot struct {
	all           []core.ReleaseFeed
	byID, aliases map[string]core.ReleaseFeed
}

func snapshotSources(feeds []core.ReleaseFeed) sourceSnapshot {
	s := sourceSnapshot{all: feeds, byID: make(map[string]core.ReleaseFeed, len(feeds)), aliases: make(map[string]core.ReleaseFeed, len(feeds))}
	for _, f := range feeds {
		if f.ID == "" {
			continue
		}
		s.byID[f.ID] = f
		s.addAlias(f.ID, f)
		if f.Name != "" {
			s.addAlias(f.Name, f)
		}
	}
	return s
}

func (s sourceSnapshot) addAlias(label string, f core.ReleaseFeed) {
	if existing, ok := s.aliases[label]; ok && existing.ID != f.ID {
		s.aliases[label] = core.ReleaseFeed{}
		return
	}
	s.aliases[label] = f
}

func (s sourceSnapshot) origin(r core.Release) core.ReleaseFeed {
	if r.IndexerID != "" {
		return s.byID[r.IndexerID]
	}
	return s.aliases[r.Indexer]
}

func (s sourceSnapshot) canUseProbeOrigin(r core.Release) bool {
	f, found := s.aliases[r.Indexer]
	return r.IndexerID == "" && (!found || f.ID != "")
}
