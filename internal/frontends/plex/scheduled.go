package plex

import (
	"context"
	"sort"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

func (s *Server) scheduledEpisodes(ctx context.Context, pr *Request, season frontend.RatingKey) []frontend.Title {
	if !s.cfg().Catalog.ShowUpcomingEpisodes || season.Kind() != frontend.KindSeason {
		return nil
	}
	schedule, ok := s.catalog().(frontend.CatalogSchedule)
	if !ok {
		return nil
	}
	ctx = withStoredPolicy(ctx)
	parent, err := s.artworkTitle(ctx, season)
	if err != nil || parent == nil || parent.Season <= 0 || !s.visibleTitle(ctx, pr.User, parent) || s.viewerGroupHidesSchedule(ctx, pr, parent) {
		return nil
	}
	episodes, err := schedule.ScheduledEpisodes(ctx, season)
	if err != nil {
		return nil
	}
	ctx = s.withRatingBatch(ctx, pr.User, episodes)
	vis := s.visibilityCtx(ctx)
	out := make([]frontend.Title, 0, len(episodes))
	for _, ep := range episodes {
		if ep.Type == frontend.TypeEpisode && titleParent(&ep) == season && ep.Released.After(s.now()) && vis.Playable(ctx, pr.User, &ep) && s.plexMetaRatingAllowed(ctx, pr.User, &ep) {
			out = append(out, ep)
		}
	}
	return out
}

func (s *Server) viewerGroupHidesSchedule(ctx context.Context, pr *Request, t *frontend.Title) bool {
	if s.episodeOrder() == nil || !viewerEpisodeOrder(t) {
		return false
	}
	show := titleShow(t)
	grouped, err := s.episodeOrder().Grouped(ctx, pr.User, []frontend.RatingKey{show})
	return err != nil || grouped[show]
}

func (s *Server) scheduledEpisode(ctx context.Context, pr *Request, key frontend.RatingKey) (*frontend.Title, error) {
	if !s.cfg().Catalog.ShowUpcomingEpisodes || key.Kind() != frontend.KindEpisode {
		return nil, frontend.ErrNotFound
	}
	schedule, ok := s.catalog().(frontend.CatalogSchedule)
	if !ok {
		return nil, frontend.ErrNotFound
	}
	ctx = withStoredPolicy(ctx)
	episodes, err := schedule.ScheduledEpisodes(ctx, key)
	if err != nil {
		return nil, err
	}
	for _, ep := range episodes {
		if ep.Key != key || ep.Type != frontend.TypeEpisode || ep.Season <= 0 || !ep.Released.After(s.now()) ||
			s.viewerGroupHidesSchedule(ctx, pr, &ep) || !s.playableTitle(ctx, pr.User, &ep) {
			continue
		}
		parent, err := s.artworkTitle(ctx, titleParent(&ep))
		if err == nil && parent != nil && parent.Type == frontend.TypeSeason && parent.Season == ep.Season &&
			titleShow(parent) == titleShow(&ep) && s.visibleTitle(ctx, pr.User, parent) {
			return &ep, nil
		}
	}
	return nil, frontend.ErrNotFound
}

func (s *Server) scheduledMetadata(ctx context.Context, pr *Request, t *frontend.Title) model.Metadata {
	md := s.metadata(ctx, pr, t, renderOpts{})
	md.Media = nil
	if !s.host.FutureRelease(ctx, *t, s.now()).IsZero() {
		md.Title += " (" + frontend.UnreleasedLabel(pr.Language) + ")"
	} else if t.IsReleased(s.now()) {
		notice := frontend.UnconfirmedReleaseNotice(pr.Language)
		if md.Summary != "" {
			notice += "\n\n" + md.Summary
		}
		md.Summary = notice
	}
	// Base artwork uses the title-scoped handler, which repeats the schedule and
	// viewer checks. Do not invoke overlays or a custom provider for placeholders.
	md.Thumb = s.thumbURL(t)
	md.Art = s.artURL(t)
	md.Image = nil
	return md
}

func (s *Server) gatedSeasonEpisodes(ctx context.Context, pr *Request, parent *frontend.Title, items []frontend.Title) []frontend.Title {
	catalog, ok := s.catalog().(frontend.GatedEpisodeCatalog)
	if !ok || parent.Type != frontend.TypeSeason {
		return nil
	}
	var aired []frontend.Title
	now := s.now()
	show := titleShow(parent)
	for _, ep := range items {
		if ep.Type == frontend.TypeEpisode && ep.Key.Kind() == frontend.KindEpisode && (titleParent(&ep) == parent.Key || show != 0 && titleShow(&ep) == show) && ep.IsReleased(now) {
			aired = append(aired, ep)
		}
	}
	waiting := catalog.GatedEpisodes(frontend.WithCatalogViewer(ctx, pr.User), aired)
	if len(waiting) == 0 {
		return nil
	}
	ctx = s.withRatingBatch(ctx, pr.User, waiting)
	vis := s.visibilityCtx(ctx)
	vis.FilterAvailable = nil
	out := make([]frontend.Title, 0, len(waiting))
	for _, ep := range vis.Available(ctx, pr.User, waiting) {
		if vis.Playable(ctx, pr.User, &ep) && s.plexMetaRatingAllowed(ctx, pr.User, &ep) {
			out = append(out, ep)
		}
	}
	return out
}

func (s *Server) gatedEpisode(ctx context.Context, pr *Request, title *frontend.Title) *frontend.Title {
	if title == nil || title.Type != frontend.TypeEpisode || !title.IsReleased(s.now()) {
		return nil
	}
	ctx = withStoredPolicy(ctx)
	parent, err := s.artworkTitle(ctx, titleParent(title))
	if err != nil || parent == nil || titleShow(parent) != titleShow(title) || !s.visibleTitle(ctx, pr.User, parent) {
		return nil
	}
	if waiting := s.gatedSeasonEpisodes(ctx, pr, parent, []frontend.Title{*title}); len(waiting) == 1 {
		return &waiting[0]
	}
	return nil
}

func appendEpisodePlaceholders(ordered, playable, waiting, future []frontend.Title) ([]frontend.Title, map[frontend.RatingKey]bool) {
	if len(waiting) == 0 && len(future) == 0 {
		return playable, nil
	}
	selected := make(map[frontend.RatingKey]frontend.Title, len(playable)+len(waiting)+len(future))
	for _, ep := range playable {
		selected[ep.Key] = ep
	}
	placeholders := make(map[frontend.RatingKey]bool, len(waiting)+len(future))
	for _, ep := range waiting {
		if _, seen := selected[ep.Key]; !seen {
			selected[ep.Key], placeholders[ep.Key] = ep, true
		}
	}
	out := make([]frontend.Title, 0, len(selected)+len(future))
	for _, ep := range ordered {
		if item, ok := selected[ep.Key]; ok {
			out = append(out, item)
		}
	}
	for _, ep := range future {
		if _, seen := selected[ep.Key]; !seen {
			selected[ep.Key], placeholders[ep.Key] = ep, true
			out = append(out, ep)
		}
	}
	// Future episodes have no position in the aired list. Only canonical
	// seasons have a scheduled tail; a viewer's custom order stays intact.
	if len(future) > 0 {
		sort.SliceStable(out, func(i, j int) bool { return out[i].Episode < out[j].Episode })
	}
	return out, placeholders
}
