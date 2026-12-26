package plex

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type posterRatingQueue interface {
	NeedsPosterRating(context.Context, *frontend.Title) bool
	QueuePosterRating(frontend.Title) bool
}

type posterRatingPageKey struct{}

const posterRatingsPerPage = 4

// Home can paint more cards than it sends. Collect candidates during artwork
// selection, then submit only posters in the final response.
type posterRatingPage struct {
	queue      posterRatingQueue
	candidates map[string]*frontend.Title
	remaining  int
}

func (s *Server) withPosterRatingPage(ctx context.Context) (context.Context, *posterRatingPage) {
	if d := s.discovery(); d != nil && d.Ratings != nil {
		if queue, ok := d.Overlays.(posterRatingQueue); ok {
			page := &posterRatingPage{queue: queue, remaining: posterRatingsPerPage}
			return context.WithValue(ctx, posterRatingPageKey{}, page), page
		}
	}
	return ctx, nil
}

func notePosterRating(ctx context.Context, title *frontend.Title, key string) {
	page, _ := ctx.Value(posterRatingPageKey{}).(*posterRatingPage)
	if page == nil || page.candidates[key] != nil || !page.queue.NeedsPosterRating(ctx, title) {
		return
	}
	if page.candidates == nil {
		page.candidates = make(map[string]*frontend.Title)
	}
	page.candidates[key] = title
}

func (p *posterRatingPage) submit(items []model.Metadata) {
	if p == nil || len(p.candidates) == 0 {
		return
	}
	for _, item := range items {
		if p.remaining == 0 {
			return
		}
		if title := p.candidates[item.RatingKey]; title != nil && item.Thumb != "" {
			delete(p.candidates, item.RatingKey)
			if p.queue.QueuePosterRating(*title) {
				p.remaining--
			}
		}
	}
}
