package plex

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Server) continueExperience(pr *Request) frontend.Continue {
	return s.continueExperienceForSection(pr, Section{})
}

func (s *Server) continueExperienceForSection(pr *Request, scope Section) frontend.Continue {
	batchOpts := frontend.EpisodeBatchOptions{Catalog: s.catalog(), State: s.state()}
	if s.episodeOrder() != nil {
		batchOpts.EpisodeOrder = s.episodeOrder()
	}
	batch := s.exp().NewEpisodeBatch(batchOpts)
	deckOpts := frontend.ContinueDeckOptions{
		Load: func(ctx context.Context, shows []frontend.RatingKey) (map[frontend.RatingKey][]frontend.Title, map[frontend.RatingKey]frontend.WatchStatus) {
			if pre, ok := s.catalog().(frontend.StoredTitlePreloader); ok && len(shows) > 1 {
				pre.PreloadStored(ctx, shows)
			}
			titles := make([]frontend.Title, 0, len(shows))
			for _, show := range shows {
				titles = append(titles, frontend.Title{Key: show, Type: frontend.TypeShow})
			}
			return batch.Load(ctx, pr.User, titles, !s.viewerRestricted(pr.User))
		},
		Hydrate: func(ctx context.Context, keys []frontend.RatingKey) []frontend.Title {
			return s.getTitles(withStoredPolicy(ctx), keys)
		},
		Unavailable: func(ctx context.Context, t *frontend.Title) bool { return s.sameDayUnavailable(ctx, pr, t) },
		Fallback: func(ctx context.Context, show frontend.RatingKey, eps []frontend.Title, prepared bool) (*frontend.Title, map[frontend.RatingKey]frontend.WatchStatus) {
			var memo showEpisodes
			if prepared {
				memo = showEpisodes{show: {eps: eps}}
			}
			return s.showOnDeck(ctx, pr, show, memo)
		},
	}
	if s.episodeOrder() != nil {
		deckOpts.Order = func(ctx context.Context, show frontend.RatingKey, eps []frontend.Title) ([]frontend.Title, error) {
			return s.episodeOrder().OrderStoredGrandchildren(ctx, pr.User, show, eps)
		}
	}
	deck := s.exp().NewContinueDeck(deckOpts)
	opts := frontend.ContinueOptions{ShowOnDeck: deck.Select, PrepareShowOnDeck: deck.Prepare, State: s.state(), Now: s.now, FavoriteShows: s.favoriteShows(),
		Grandchildren: func(ctx context.Context, k frontend.RatingKey) ([]frontend.Title, error) {
			return s.metadataGrandchildren(frontend.WithNoContainerExpand(ctx), pr, k)
		},
		Unrestricted: func(u *frontend.Viewer) bool { return !s.viewerRestricted(u) },
		NextEpisode: func(ctx context.Context, k frontend.RatingKey) (*frontend.Title, error) {
			if local, ok := s.catalog().(frontend.ContinueEpisodesCatalog); ok {
				next, err := local.ContinueEpisodes(ctx, []frontend.RatingKey{k})
				if err != nil {
					return nil, err
				}
				if t := next[k]; t != nil {
					return t, nil
				}
				return nil, frontend.ErrNotFound
			}
			return s.catalog().NextEpisode(ctx, k)
		}, Visible: s.visibleTitle,
		PreloadRatings: func(ctx context.Context, viewer *frontend.User, items []frontend.Title) context.Context {
			// Keep inherited series policy with the selected candidates for this
			// request, even when the shared catalog cache changes generation.
			return s.withRatingBatch(s.withSeriesRows(ctx, viewer, items), viewer, items)
		},
		SameDayUnavailable: func(ctx context.Context, t *frontend.Title) bool { return s.sameDayUnavailable(ctx, pr, t) },
		GetTitles:          s.getTitles,
		OnError:            func(err error) { s.log.Warn("load in-progress", "err", err) }}
	if scope.ID != 0 {
		vis := s.sectionVisibility(s.ctx, scope)
		opts.Visible = func(ctx context.Context, u *frontend.User, t *frontend.Title) bool {
			return s.visibleTitleWith(ctx, vis, u, t)
		}
		opts.SectionAllowed = func(u *frontend.Viewer, t frontend.MediaType) bool {
			return titleInSectionType(t, scope.Type) && s.canSeeSection(u, scope.ID)
		}
	}
	// Checking a selected episode's visibility loads its parent series. Read
	// those parents together before walking the history candidates; otherwise
	// a cold cache hydrates each show's facts, counts and dates separately.
	// Keep Get's normal freshness and policy checks after this stored preload.
	if pre, ok := s.catalog().(frontend.StoredTitlePreloader); ok {
		opts.PrefetchTitles = pre.PreloadStored
	}
	if s.discovery() != nil && s.discovery().Personal != nil {
		opts.Filter = s.discovery().Personal.FilterContinue
	}
	if s.episodeOrder() != nil {
		opts.EpisodeOrder = s.episodeOrder()
	}
	if local, ok := s.catalog().(frontend.ContinueEpisodesCatalog); ok {
		opts.NextEpisodes = local.ContinueEpisodes
	}
	opts.Filter = s.exp().ContinueFilter(opts.State, opts.Filter)
	return s.exp().NewContinue(opts)
}
