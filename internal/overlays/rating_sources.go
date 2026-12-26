package overlays

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/ratings"
)

type ratingSourceRegistry struct {
	Sources      []ratings.Source `json:"sources"`
	DefaultOrder []string         `json:"defaultOrder"`
}

// NeedsPosterRating checks whether an active poster layer depends on a
// missing provider lookup. It only reads facts already prepared for the page.
func (s *Service) NeedsPosterRating(ctx context.Context, title *core.Title) bool {
	if s.o.Ratings == nil || title.Key == 0 || title.Adult ||
		(title.Type != core.TypeMovie && title.Type != core.TypeShow) {
		return false
	}
	cfg, err := s.resolvedSettings(ctx)
	if err != nil || !cfg.Enabled || !(cfg.Ratings || cfg.Status && cfg.RibbonTrigger == RibbonTriggerTopRated) {
		return false
	}
	return s.o.Ratings.NeedsPosterLookup(ctx, title, cfg.RatingSources)
}

// QueuePosterRating submits an already selected row poster to the ratings worker.
func (s *Service) QueuePosterRating(title core.Title) bool {
	return s.o.Ratings.QueueVisible(title)
}

func (s *Service) ratingSources(ctx context.Context) (ratingSourceRegistry, error) {
	var cfg ratings.Settings
	if s.o.Ratings != nil {
		var err error
		cfg, err = s.o.Ratings.Settings(ctx)
		if err != nil {
			return ratingSourceRegistry{}, err
		}
	}
	sources := ratings.PosterSources(cfg, s.o.CatalogueRatings == nil || s.o.CatalogueRatings())
	for _, set := range s.PluginBadgeSets(ctx) {
		if set.RatingMark != "" {
			sources = append(sources, ratings.Source{ID: set.LayerKey, Label: set.Label, Mark: set.RatingMark})
		}
	}
	out := ratingSourceRegistry{Sources: sources, DefaultOrder: []string{}}
	catalogue := ratings.CataloguePosterSource()
	slots := []string{""}
	if cfg.Enabled {
		slots = []string{cfg.Critic, cfg.Audience}
	}
	for _, id := range slots {
		if id == "" {
			id = catalogue
		}
		for _, source := range sources {
			if source.ID == id && !slices.Contains(out.DefaultOrder, id) {
				out.DefaultOrder = append(out.DefaultOrder, id)
				break
			}
		}
	}
	return out, nil
}

func selectPosterRatings(ids []string, badges []ratings.Badge) []ratings.Badge {
	available := make(map[string]ratings.Badge, len(badges))
	for _, badge := range badges {
		if _, exists := available[badge.Source]; !exists && badge.Valid() {
			available[badge.Source] = badge
		}
	}
	var out []ratings.Badge
	for _, id := range ids {
		if b, ok := available[id]; ok {
			out = append(out, b)
			delete(available, id)
		}
	}
	return out
}

func pluginRatings(sets []PluginBadgeSet, labels map[string][]string) []ratings.Badge {
	var out []ratings.Badge
	for _, set := range sets {
		values := labels[set.LayerKey]
		if set.RatingMark == "" || len(values) != 1 {
			continue
		}
		rawValue, rawScale, ok := strings.Cut(values[0], "/")
		value, ve := strconv.ParseFloat(rawValue, 64)
		scale, se := strconv.ParseFloat(rawScale, 64)
		b := ratings.Badge{Source: set.LayerKey, Mark: set.RatingMark, Value: value, Scale: scale}
		if ok && ve == nil && se == nil && b.Valid() {
			out = append(out, b)
		}
	}
	return out
}

func ratingMark(b ratings.Badge) string {
	if b.Mark != "" {
		return b.Mark
	}
	if mark := ratings.PosterMark(b.Source); mark != "" {
		return mark
	}
	return studioRatingSourceName(b.Source)
}
