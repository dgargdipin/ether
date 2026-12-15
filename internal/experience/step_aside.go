package experience

import (
	"context"
	"slices"
	"strconv"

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
	// State reads viewer watch progress on Ether so in-progress titles stay
	// visible and playable.
	State core.State
	// Sessions returns active playback sessions on Ether.
	Sessions func() []*core.PlaySession
}

// StepAside keeps held movies and complete shows out of browsing while
// protecting playback and deliberate title lookups.
type StepAside struct {
	opts StepAsideOptions
}

type stepAsideSnapshot struct {
	movies    map[core.RatingKey]struct{}
	fullShows map[core.RatingKey]struct{}
}

// viewerProgress tracks rating keys that must stay visible and playable for one
// viewer despite being held by a step-aside server.
//
// Playback on Ether keeps the movie or the whole show visible for that viewer
// until the viewer finishes or clears their progress.
type viewerProgress struct {
	items map[core.RatingKey]struct{}
	shows map[core.RatingKey]struct{}
}

func (p viewerProgress) hasItem(k core.RatingKey) bool {
	_, ok := p.items[k]
	return ok
}

func (p viewerProgress) hasShow(k core.RatingKey) bool {
	_, ok := p.shows[k]
	return ok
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

// HidesShow reports whether the viewer should see this show and its children.
func (s *StepAside) HidesShow(ctx context.Context, show core.RatingKey) bool {
	if core.DiscoveryRulesWaived(ctx) {
		return false
	}
	c := s.snapshot()
	if c == nil {
		return false
	}
	_, full := c.fullShows[show]
	return full && !s.viewerProgress(ctx, core.CatalogViewerID(ctx)).hasShow(show)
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
// while preserving titles in progress for the request's viewer on Ether.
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
	if c == nil || len(ts) == 0 || core.DiscoveryRulesWaived(ctx) {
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
	prog := s.viewerProgress(ctx, core.CatalogViewerID(ctx))
	out := make([]core.Title, 0, len(ts))
	for i := range ts {
		if !c.hidden(&ts[i], prog) {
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

func (c *stepAsideSnapshot) hidden(t *core.Title, prog viewerProgress) bool {
	if t.Key.Kind() == core.KindMovie {
		_, held := c.movies[t.Key]
		return held && !prog.hasItem(t.Key)
	}
	show := stepAsideShow(t)
	_, full := c.fullShows[show]
	return full && !prog.hasShow(show) && !prog.hasItem(t.Key)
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

func (s *StepAside) viewerProgress(ctx context.Context, viewerID int64) viewerProgress {
	if viewerID == 0 {
		return viewerProgress{}
	}
	load := func() (viewerProgress, error) {
		p := viewerProgress{
			items: map[core.RatingKey]struct{}{},
			shows: map[core.RatingKey]struct{}{},
		}
		var episodeShows map[core.RatingKey]core.RatingKey
		if s.opts.Held != nil {
			episodeShows = s.opts.Held().EpisodeShows
		}
		mark := func(k core.RatingKey) {
			switch k.Kind() {
			case core.KindMovie:
				p.items[k] = struct{}{}
			case core.KindEpisode:
				p.items[k] = struct{}{}
				if k.Allocated() {
					if show := episodeShows[k]; show != 0 {
						p.shows[show] = struct{}{}
					}
				} else {
					p.shows[core.ShowKey(k.TMDB())] = struct{}{}
				}
			}
		}
		if s.opts.State != nil {
			if rows, err := s.opts.State.InProgress(ctx, viewerID, 500); err == nil {
				for _, st := range rows {
					if st.ViewOffset > 0 && st.ViewCount == 0 {
						mark(st.Key)
					}
				}
			}
		}
		if s.opts.Sessions != nil {
			for _, sess := range s.opts.Sessions() {
				if sess != nil && sess.UserID == viewerID && sess.Key != 0 {
					mark(sess.Key)
				}
			}
		}
		return p, nil
	}
	got, _ := reqmemo.Do(ctx, "experience:step-aside-progress:"+strconv.FormatInt(viewerID, 10), load)
	return got
}

// ProgressKeys returns only the viewer's protected titles and their containers.
func (s *StepAside) ProgressKeys(ctx context.Context, viewer int64) []core.RatingKey {
	prog := s.viewerProgress(ctx, viewer)
	keys := make([]core.RatingKey, 0, len(prog.items)+len(prog.shows))
	for _, group := range []map[core.RatingKey]struct{}{prog.items, prog.shows} {
		for key := range group {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}
