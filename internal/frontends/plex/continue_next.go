package plex

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

type indexedContinueKey struct{}

type onDeckFallbackPageKey struct{}

type onDeckFallbackPage struct {
	episodes map[frontend.RatingKey][]frontend.Title
	state    map[frontend.RatingKey]frontend.WatchStatus
}

// prepareOnDeckFallbackState reads watch state for the uncovered shows in
// this history window. Use the same listed episodes as the per-show path,
// including its owned-library scope and episode order.
func (s *Server) prepareOnDeckFallbackState(ctx context.Context, pr *Request, shows []frontend.RatingKey) context.Context {
	page := onDeckFallbackPage{episodes: make(map[frontend.RatingKey][]frontend.Title, len(shows))}
	episodeLists := make([][]frontend.Title, 0, len(shows))
	for _, show := range shows {
		if _, loaded := page.episodes[show]; loaded {
			continue
		}
		episodes := s.showOnDeckEpisodes(ctx, pr, show, nil)
		page.episodes[show] = episodes
		episodeLists = append(episodeLists, episodes)
	}
	page.state = s.stateFor(ctx, pr, episodeLists...)
	return context.WithValue(ctx, onDeckFallbackPageKey{}, page)
}

func indexedContinue(ctx context.Context) bool {
	_, global := ctx.Value(indexedContinueKey{}).(struct{})
	return global || buildingHomeScreen(ctx)
}

func (s *Server) continueExperience(pr *Request) frontend.Continue {
	return s.continueExperienceForSection(pr, Section{})
}

// prepareProgressVisibility includes the actual show rows used by inherited
// policy checks. A show's label facts can differ from those on its episode.
func prepareProgressVisibility(ctx context.Context, vis frontend.Visibility, viewer *frontend.User, titles []frontend.Title) context.Context {
	parents, _ := ctx.Value(seriesRowsKey{}).(map[frontend.RatingKey]frontend.Title)
	var candidates []frontend.Title
	seen := make(map[frontend.RatingKey]bool)
	for _, title := range titles {
		parent := parents[title.ShowKey]
		if parent.Key == 0 || seen[parent.Key] {
			continue
		}
		seen[parent.Key] = true
		if candidates == nil {
			candidates = slices.Clone(titles)
		}
		candidates = append(candidates, parent)
	}
	if candidates == nil {
		candidates = titles
	}
	return vis.PrepareTitles(ctx, viewer, candidates)
}

func (s *Server) continueExperienceForSection(pr *Request, scope Section) frontend.Continue {
	batchOpts := frontend.EpisodeBatchOptions{Catalog: s.catalog(), State: s.state()}
	if s.episodeOrder() != nil {
		batchOpts.EpisodeOrder = s.episodeOrder()
	}
	batch := s.exp().NewEpisodeBatch(batchOpts)
	vis := frontend.Visibility{Policy: s.policy()}
	deckOpts := frontend.ContinueDeckOptions{
		Load: func(ctx context.Context, shows []frontend.RatingKey) (map[frontend.RatingKey][]frontend.Title, map[frontend.RatingKey]frontend.WatchStatus) {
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
		PrepareAvailability: func(ctx context.Context, titles []frontend.Title) func(*frontend.Title) bool {
			return s.sameDayUnavailableFunc(ctx, pr, titles)
		},
		Fallback: func(ctx context.Context, show frontend.RatingKey, eps []frontend.Title, prepared bool) (*frontend.Title, map[frontend.RatingKey]frontend.WatchStatus) {
			if page, ok := ctx.Value(onDeckFallbackPageKey{}).(onDeckFallbackPage); ok && !prepared {
				if episodes, loaded := page.episodes[show]; loaded {
					var states map[frontend.RatingKey]frontend.WatchStatus
					if page.state != nil && len(episodes) > 0 {
						// Recency belongs to this show's episodes only.
						states = make(map[frontend.RatingKey]frontend.WatchStatus, len(episodes))
						for _, episode := range episodes {
							if status, ok := page.state[episode.Key]; ok {
								states[episode.Key] = status
							}
						}
					}
					return s.selectShowOnDeck(ctx, pr, episodes, states), states
				}
			}
			var memo showEpisodes
			if prepared {
				memo = showEpisodes{show: {eps: eps}}
			}
			return s.showOnDeck(ctx, pr, show, memo)
		},
	}
	facts, hasFacts := s.catalog().(frontend.ProgressReleaseFactsBatch)
	deckOpts.PrepareFallback = func(ctx context.Context, shows []frontend.RatingKey) context.Context {
		if hasFacts {
			ctx = facts.WithProgressReleaseFacts(ctx, shows)
		}
		return s.prepareOnDeckFallbackState(ctx, pr, shows)
	}
	if order := s.episodeOrder(); order != nil {
		deckOpts.PrepareOrder = func(ctx context.Context, shows []frontend.RatingKey) context.Context {
			if !reqmemo.Active(ctx) {
				ctx = reqmemo.With(ctx)
			}
			ctx = reqmemo.WithPageSnapshot(ctx)
			// Grouped loads effective preferences (including specials) for
			// this batch and primes stored group layouts. The individual
			// order operation still applies each show's ordering rules.
			_, _ = order.Grouped(ctx, pr.User, shows)
			return ctx
		}
	}
	deckOpts.Order = func(ctx context.Context, show frontend.RatingKey, eps []frontend.Title) ([]frontend.Title, error) {
		if order := s.episodeOrder(); order != nil {
			var err error
			eps, err = order.OrderStoredGrandchildren(ctx, pr.User, show, eps)
			if err != nil {
				return nil, err
			}
		}
		return vis.Listed(frontend.WithCatalogViewer(ctx, pr.User), eps), nil
	}
	deck := s.exp().NewContinueDeck(deckOpts)
	opts := frontend.ContinueOptions{ShowOnDeck: deck.Select, PrepareShowOnDeck: deck.Prepare, State: s.state(), Now: s.now, FavoriteShowsFor: s.favoriteShowsFor(),
		Grandchildren: func(ctx context.Context, k frontend.RatingKey) ([]frontend.Title, error) {
			return s.metadataGrandchildren(frontend.WithNoContainerExpand(ctx), pr, k)
		},
		Listed: func(ctx context.Context, titles []frontend.Title) []frontend.Title {
			return vis.Listed(frontend.WithCatalogViewer(ctx, pr.User), titles)
		}, PrepareVisibility: func(ctx context.Context, viewer *frontend.User, titles []frontend.Title) context.Context {
			return prepareProgressVisibility(ctx, vis, viewer, titles)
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
		}, Visible: func(ctx context.Context, u *frontend.User, title *frontend.Title) bool {
			if title != nil && s.isExpKindKey(title.Key) {
				return s.canSeePluginTitle(ctx, u, title)
			}
			return s.visibleTitle(ctx, u, title)
		},
		PreloadRatings: func(ctx context.Context, viewer *frontend.User, items []frontend.Title) context.Context {
			// Keep inherited series policy with the selected candidates for this
			// request, even when the shared catalog cache changes generation.
			return s.withRatingBatch(s.withSeriesRows(ctx, viewer, items), viewer, items)
		},
		SameDayUnavailable: func(ctx context.Context, t *frontend.Title) bool { return s.sameDayUnavailable(ctx, pr, t) },
		PrepareAvailability: func(ctx context.Context, titles []frontend.Title) func(*frontend.Title) bool {
			return s.sameDayUnavailableFunc(ctx, pr, titles)
		},
		GetTitles: s.getTitles,
		OnError:   func(err error) { s.log.Warn("load in-progress", "err", err) }}
	if scope.ID != 0 {
		vis := s.sectionVisibility(s.ctx, scope)
		opts.Listed = func(ctx context.Context, titles []frontend.Title) []frontend.Title {
			return vis.Listed(frontend.WithCatalogViewer(ctx, pr.User), titles)
		}
		opts.PrepareVisibility = func(ctx context.Context, viewer *frontend.User, titles []frontend.Title) context.Context {
			return prepareProgressVisibility(ctx, vis, viewer, titles)
		}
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
	// Continue preloads the parent batch before calling the deck loader.
	// Keep Get's normal freshness and policy checks after this stored preload.
	if pre, ok := s.catalog().(frontend.StoredTitlePreloader); ok {
		opts.PrefetchTitles = pre.PreloadStored
	}
	// The stored-title preload can resolve each show's library default while
	// loading episode orders. Give it the same membership batch as the deck.
	if members, ok := s.catalog().(frontend.ProgressSeriesMembershipCatalog); ok {
		opts.WithOnDeckContext = members.WithProgressSeriesMembership
	}
	if s.discovery() != nil && s.discovery().Personal != nil {
		opts.Filter = s.discovery().Personal.FilterContinue
	}
	if s.episodeOrder() != nil {
		opts.EpisodeOrder = s.episodeOrder()
	}
	if local, ok := s.catalog().(frontend.ContinueEpisodesCatalog); ok {
		reader, indexed := s.catalog().(frontend.HomeEpisodeSuccessors)
		if indexed {
			opts.IndexedHome = indexedContinue
		} else {
			opts.IndexedHome = buildingHomeScreen
		}
		opts.NextEpisodes = func(ctx context.Context, keys []frontend.RatingKey) (map[frontend.RatingKey]*frontend.Title, error) {
			var rows map[frontend.RatingKey]*frontend.Title
			var err error
			if indexed && pr.User != nil && indexedContinue(ctx) {
				rows, err = reader.HomeNextEpisodes(ctx, pr.User.ID, keys)
			} else {
				rows, err = local.ContinueEpisodes(ctx, keys)
			}
			if err != nil {
				responseexpiry.Note(ctx, s.now())
			}
			return rows, err
		}
	}
	opts.Filter = s.exp().ContinueFilter(opts.State, opts.Filter)
	return s.exp().NewContinue(opts)
}
