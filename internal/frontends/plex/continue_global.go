package plex

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// readGlobalContinueHub applies row membership to the existing bounded mixed
// resume and episode-anchor windows before cutting the Plex deck.
func (s *Server) readGlobalContinueHub(ctx context.Context, pr *Request, sec Section, ids []int, count int) hubSpec {
	hs := hubSpec{
		Hub: frontend.Hub{
			ID: "continueWatching", Context: "hub.continueWatching",
			Title: "Continue Watching", TitleMessage: rowtext.Label("Continue Watching"),
			Style: "hero", Promoted: true,
		},
		key: "/hubs/continueWatching/items", included: true, noPromoted: true, membershipChecked: true, progress: true,
	}
	if ids != nil && len(ids) == 0 {
		return hs
	}
	ctx = withStoredPolicy(frontend.WithCatalogViewer(ctx, pr.User))
	ctx = context.WithValue(ctx, indexedContinueKey{}, struct{}{})
	vis := s.visibilityCtx(ctx)
	if sec.ID != 0 {
		ids = []int{sec.ID}
		vis = s.sectionVisibility(ctx, sec)
	}
	admittedCtx := ctx
	admit := func(items []frontend.Title, state map[frontend.RatingKey]frontend.WatchStatus) []frontend.Title {
		items = s.onDeckWindowed(items, state)
		if sec.ID != 0 && isKindSection(sec) && sec.PluginID == "" && isVideoSection(sec) {
			items, _ = s.scopedSectionMembers(ctx, sec, items)
		}
		if ids != nil {
			items = s.continueDirectoryItems(ctx, items, ids)
		}
		if loader, ok := s.catalog().(frontend.RowFactsLoader); ok {
			items = loader.LoadRowFacts(ctx, items)
		}
		admittedCtx = s.withSeriesRows(ctx, pr.User, items)
		admittedCtx = prepareProgressVisibility(admittedCtx, frontend.Visibility{Policy: vis.Policy}, pr.User, items)
		return s.openableTitlesWith(admittedCtx, vis, pr.User, items, false)
	}

	count = min(count, plexOnDeckLimit)
	hc := s.hubContext(pr, 0)
	hc.HomeScoped = isKindSection(sec) && isVideoSection(sec)
	edits, _ := s.recommender().(frontend.HomeCollectionSource)
	selector := s.continueExperience(pr)
	resumeCtx := frontend.WithMovieResumeCutoff(ctx, s.onDeckSince())
	small, pageAware := selector.(frontend.ContinuePageSource)
	pageFirst := pageAware && count < plexOnDeckLimit && sec.ID == 0 && ids == nil && pr.User != nil && s.viewerRestricted(pr.User)
	if pageFirst && edits != nil {
		// Collection rules can reorder or remove any item in the full deck.
		reader, known := edits.(frontend.HomeCollectionEditSource)
		pageFirst = known && !reader.HasEtherHubCollectionEdit(ctx, pr.User, hc, hs.Hub)
	}
	if pageFirst {
		hs.Items, hs.state = small.AdmittedPage(resumeCtx, pr.User, count+1, admit)
	} else {
		items, state := selector.Row(resumeCtx, pr.User, "", 0)
		hs.Items, hs.state = admit(items, state), state
	}
	if !pageFirst && edits != nil && len(hs.Items) > 0 {
		presentedMovies := make(map[frontend.RatingKey]bool)
		for i := range hs.Items {
			item := &hs.Items[i]
			if base, published := s.kindSectionBaseForTitle(admittedCtx, item); published && base == plexBaseMovie &&
				kindTypeForBase(base, string(item.Type), item) == string(frontend.TypeMovie) {
				presentedMovies[item.Key] = true
			}
		}
		editCtx := frontend.WithCollectionRowPresentedMovies(admittedCtx, presentedMovies)
		hs.Hub = edits.ApplyEtherHubCollection(editCtx, pr.User, hc, hs.Hub)
	}
	hs.More = count < plexOnDeckLimit && len(hs.Items) > count
	hs.Items = hs.Items[:min(len(hs.Items), count)]
	return hs
}

func (s *Server) continueDirectoryItems(ctx context.Context, items []frontend.Title, ids []int) []frontend.Title {
	sections := s.sectionsForTitles(ctx, items)
	return slices.DeleteFunc(items, func(item frontend.Title) bool {
		sec, ok := sections[item.Key]
		return !ok || !slices.Contains(ids, sec.ID)
	})
}
