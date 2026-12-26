package experience

import (
	"context"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

type StepAsideHeld = core.StepAsideHeld

// StepAsideOptions configures protocol-scoped step-aside filtering.
//
// Each surface uses the snapshot from connected servers of its own protocol.
type StepAsideOptions struct {
	// IndexedShows supplies the last published TV decisions for this protocol.
	IndexedShows func() (map[core.RatingKey]struct{}, uint64)
	// Held returns the current in-memory matched-title snapshot.
	Held func() StepAsideHeld
	// Sessions returns active playback sessions on Ether.
	Sessions func() []*core.PlaySession
	// EpisodeParents resolves stored metadata for episodes with allocated keys.
	EpisodeParents func(context.Context, core.RatingKey) (season, show core.RatingKey)
}

// StepAside keeps held movies and complete shows out of browsing while
// protecting the current viewer's playback.
type StepAside struct {
	opts StepAsideOptions
}

type stepAsideSnapshot struct {
	movies    map[core.RatingKey]struct{}
	fullShows map[core.RatingKey]struct{}
}

// NewStepAside constructs a StepAside policy.
func NewStepAside(opts StepAsideOptions) *StepAside {
	return &StepAside{opts: opts}
}

// Active reports whether any step-aside server currently holds matched titles.
func (s *StepAside) Active() bool { return s.Generation() != 0 }

// Generation returns the current held-set revision, or 0 when inactive.
func (s *StepAside) Generation() uint64 {
	if s == nil || s.opts.Held == nil {
		return 0
	}
	h := s.opts.Held()
	shows, rev := s.indexedShows()
	if len(h.Movies) == 0 && len(h.Episodes) == 0 && len(shows) == 0 {
		return 0
	}
	return h.Rev*1099511628211 ^ rev
}

// HoldsTitle reports membership independently of request and viewer state.
func (s *StepAside) HoldsTitle(t *core.Title) bool {
	snap := s.snapshot()
	return t != nil && snap != nil && snap.matchesRaw(t)
}

// HidesShow checks whether the show itself is hidden.
func (s *StepAside) HidesShow(ctx context.Context, show core.RatingKey) bool {
	return s.HidesTitle(ctx, &core.Title{Key: show})
}

// HidesTitle applies step-aside to a single title, including direct lookups.
func (s *StepAside) HidesTitle(ctx context.Context, t *core.Title) bool {
	if !s.HoldsTitle(t) {
		return false
	}
	_, protected := s.viewerSessionKeys(ctx, core.CatalogViewerID(ctx))[t.Key]
	return !protected
}

// WrapAvailable composes base availability filtering with step-aside filtering.
func (s *StepAside) WrapAvailable(base func(context.Context, []core.Title) []core.Title) func(context.Context, []core.Title) []core.Title {
	return func(ctx context.Context, ts []core.Title) []core.Title {
		if base != nil {
			ts = base(ctx, ts)
		}
		return s.FilterAvailable(ctx, ts)
	}
}

// FilterAvailable removes movies, fully held shows/seasons, and held episodes
// while preserving titles with an open playback session for the request's viewer.
func (s *StepAside) FilterAvailable(ctx context.Context, ts []core.Title) []core.Title {
	return s.filter(ctx, ts, s.snapshot())
}

// FilterTV applies whole-show visibility on catalogue paths which already
// handle movie visibility elsewhere.
func (s *StepAside) FilterTV(ctx context.Context, ts []core.Title) []core.Title {
	snap := s.snapshot()
	if snap != nil {
		snap.movies = nil
	}
	return s.filter(ctx, ts, snap)
}

func (s *StepAside) filter(ctx context.Context, ts []core.Title, c *stepAsideSnapshot) []core.Title {
	if c == nil || len(ts) == 0 {
		return ts
	}
	anyCandidate := false
	for i := range ts {
		if c.matchesRaw(&ts[i]) {
			anyCandidate = true
			break
		}
	}
	if !anyCandidate {
		return ts
	}
	keys := s.viewerSessionKeys(ctx, core.CatalogViewerID(ctx))
	out := make([]core.Title, 0, len(ts))
	for i := range ts {
		if _, protected := keys[ts[i].Key]; protected || !c.matchesRaw(&ts[i]) {
			out = append(out, ts[i])
		}
	}
	return out
}

func stepAsideShow(t *core.Title) core.RatingKey {
	switch t.Key.Kind() {
	case core.KindShow:
		return t.Key
	case core.KindSeason:
		if t.ShowKey != 0 {
			return t.ShowKey
		}
		return t.Key.Parent()
	case core.KindEpisode:
		if t.ShowKey != 0 {
			return t.ShowKey
		}
		return t.Key.Parent().Parent()
	default:
		return 0
	}
}

func (c *stepAsideSnapshot) matchesRaw(t *core.Title) bool {
	if t.Key.Kind() == core.KindMovie {
		_, ok := c.movies[t.Key]
		return ok
	}
	_, ok := c.fullShows[stepAsideShow(t)]
	return ok
}

func (s *StepAside) snapshot() *stepAsideSnapshot {
	if s == nil || s.opts.Held == nil {
		return nil
	}
	h := s.opts.Held()
	shows, _ := s.indexedShows()
	if len(h.Movies) == 0 && len(shows) == 0 {
		return nil
	}
	return &stepAsideSnapshot{movies: h.Movies, fullShows: shows}
}

func (s *StepAside) indexedShows() (map[core.RatingKey]struct{}, uint64) {
	if s.opts.IndexedShows != nil {
		return s.opts.IndexedShows()
	}
	return nil, 0
}

func (s *StepAside) viewerSessionKeys(ctx context.Context, viewerID int64) map[core.RatingKey]struct{} {
	if viewerID == 0 || s.opts.Sessions == nil {
		return nil
	}
	load := func() (map[core.RatingKey]struct{}, error) {
		var keys map[core.RatingKey]struct{}
		for _, sess := range s.opts.Sessions() {
			if sess == nil || sess.UserID != viewerID || sess.PreparedOnly || !core.SessionVisible(sess) {
				continue
			}
			key := sess.Key
			if key.Kind() != core.KindMovie && key.Kind() != core.KindEpisode {
				continue
			}
			if keys == nil {
				keys = make(map[core.RatingKey]struct{})
			}
			keys[key] = struct{}{}
			if key.Kind() == core.KindEpisode {
				season := key.Parent()
				show := season.Parent()
				if key.Allocated() && s.opts.EpisodeParents != nil {
					season, show = s.opts.EpisodeParents(ctx, key)
				}
				if key.Allocated() && show == 0 && s.opts.Held != nil {
					show = s.opts.Held().EpisodeShows[key]
				}
				if season != 0 {
					keys[season] = struct{}{}
				}
				if show != 0 {
					keys[show] = struct{}{}
				}
			}
		}
		return keys, nil
	}
	got, _ := reqmemo.Do(ctx, fmt.Sprintf("experience:step-aside-sessions:%p:%d", s, viewerID), load)
	return got
}

// ActiveSessionKeys returns the viewer's protected titles and their containers.
func (s *StepAside) ActiveSessionKeys(ctx context.Context) []core.RatingKey {
	set := s.viewerSessionKeys(ctx, core.CatalogViewerID(ctx))
	keys := make([]core.RatingKey, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
