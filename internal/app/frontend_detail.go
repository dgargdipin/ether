package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/ratings"
)

type detailPersonalization struct {
	micro   func(context.Context, *core.User, *core.Title, time.Time) core.MicroReason
	enabled func() bool
	ratings *ratings.Service
	now     func() time.Time
}

func (s *surfaceExperience) DetailFacts(ctx context.Context, viewer *core.Viewer, title core.Title) frontend.DetailFacts {
	facts := s.ratingFact(ctx, viewer, []core.Title{title}, true)[title.Key]
	if header := s.detailHeader(ctx, viewer, title); header != "" {
		facts.Header = header
	}
	return facts
}

func (s *surfaceExperience) PageRatings(ctx context.Context, viewer *core.Viewer, titles []core.Title) map[core.RatingKey]frontend.DetailFacts {
	return s.ratingFact(ctx, viewer, titles, false)
}

func (s *surfaceExperience) detailHeader(ctx context.Context, viewer *core.Viewer, title core.Title) string {
	if s == nil || s.detail.micro == nil || s.detail.enabled == nil || !s.detail.enabled() || viewer == nil || title.Key == 0 {
		return ""
	}
	now := time.Now()
	if s.detail.now != nil {
		now = s.detail.now()
	}
	cp := title
	reason := s.detail.micro(ctx, viewer, &cp, now)
	if reason.Empty() {
		return ""
	}
	return reason.Header
}

func (s *surfaceExperience) ratingFact(ctx context.Context, viewer *core.Viewer, titles []core.Title, detail bool) map[core.RatingKey]frontend.DetailFacts {
	out := map[core.RatingKey]frontend.DetailFacts{}
	if s == nil || s.detail.ratings == nil || viewer == nil {
		return out
	}
	cfg, err := s.detail.ratings.Settings(ctx)
	if err != nil || !cfg.Enabled {
		return out
	}
	cached, err := s.detail.ratings.CachedMany(ctx, titles)
	if err != nil {
		return out
	}
	for _, title := range titles {
		if title.Key == 0 || (title.Type != core.TypeMovie && title.Type != core.TypeShow) {
			continue
		}
		if _, done := out[title.Key]; done {
			continue
		}
		badges, ok := cached[title.Key]
		if !ok && detail {
			s.detail.ratings.Queue(title)
		}
		presented := ratings.PresentTitle(cfg, badges, &title)
		fact := frontend.DetailFacts{RatingsKnown: true, Community: presented.Community, Critic: presented.Critic}
		for _, source := range presented.Sources {
			fact.Sources = append(fact.Sources, frontend.ExternalRating{Source: source.Source, Name: source.Name, Display: source.Display, Score: source.Score, Votes: source.Votes})
		}
		out[title.Key] = fact
	}
	return out
}

// PageCachedRatings shares Plex's owner-keyed cache, exposing each provider on its native scale.
func (s *surfaceExperience) PageCachedRatings(ctx context.Context, viewer *core.Viewer, titles []core.Title, detail bool) map[core.RatingKey][]frontend.RatingScore {
	out := map[core.RatingKey][]frontend.RatingScore{}
	if s == nil || s.detail.ratings == nil || viewer == nil {
		return out
	}
	cfg, err := s.detail.ratings.Settings(ctx)
	if err != nil || !cfg.Enabled {
		return out
	}
	cached, err := s.detail.ratings.CachedMany(ctx, titles)
	if err != nil {
		return out
	}
	for _, title := range titles {
		if title.Type != core.TypeMovie && title.Type != core.TypeShow {
			continue
		}
		if _, ok := cached[title.Key]; !ok && detail && title.Key != 0 {
			s.detail.ratings.Queue(title)
		}
		for _, b := range ratings.CanonicalBadges(cached[title.Key]) {
			r := frontend.RatingScore{Source: b.Source, Value: b.Value, Scale: b.Scale, Votes: max(0, b.Votes), Kind: "audience"}
			switch b.Source {
			case "tomatoes":
				r.Kind, r.State = "critic", "rotten"
				if b.State == "certified" {
					r.State = "certified"
				} else if b.Value/b.Scale >= .6 {
					r.State = "fresh"
				}
			case "metacritic":
				r.Kind = "critic"
			case "popcorn":
				r.State = "spilled"
				if b.Value/b.Scale >= .6 {
					r.State = "upright"
				}
			}
			out[title.Key] = append(out[title.Key], r)
		}
	}
	return out
}
