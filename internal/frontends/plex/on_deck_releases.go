package plex

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Server) withDetailedReleasePage(ctx context.Context, pr *Request, items []frontend.Title) context.Context {
	pre, ok := s.svc().variants.(frontend.OnDeckReleasePageBatch)
	if !ok {
		return ctx
	}
	playable := s.releasePageTitles(ctx, pr, items, true)
	if len(playable) < 2 {
		return ctx
	}
	return pre.WithOnDeckReleasePage(ctx, playable)
}

func (s *Server) withHubReleaseSetPage(ctx context.Context, pr *Request, items []frontend.Title) context.Context {
	pre, ok := s.svc().variants.(frontend.HubReleaseSetPageBatch)
	if !ok || publishedCardVersions(ctx) {
		return ctx
	}
	playable := s.releasePageTitles(ctx, pr, items, false)
	if len(playable) < 2 {
		return ctx
	}
	return pre.WithHubReleaseSetPage(ctx, playable)
}

func (s *Server) releasePageTitles(ctx context.Context, pr *Request, items []frontend.Title, detailed bool) []frontend.Title {
	if pr.User == nil || len(items) < 2 || ctx.Err() != nil {
		return nil
	}
	now := s.now()
	var playable []frontend.Title
	for _, title := range items {
		if (title.Type != frontend.TypeMovie && title.Type != frontend.TypeEpisode) ||
			s.isExpKindKey(title.Key) || !s.host.FutureRelease(ctx, title, now).IsZero() {
			continue
		}
		caps := s.clientCapsForKey(pr, title.Key)
		if caps.Protocol == "plex" && (!detailed || !caps.Download) {
			playable = append(playable, title)
		}
	}
	return playable
}
