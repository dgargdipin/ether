package collections

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
)

// WithPluginMemberPoster resolves a renderer reference for a plugin member.
func WithPluginMemberPoster(resolve func(context.Context, core.RatingKey) string) Option {
	return func(s *Service) { s.pluginMemberPoster = resolve }
}

type etherPosterSample struct {
	titles         []core.Title
	build, expires time.Time
}

func (s *Service) etherRowArtwork(ctx context.Context, row *specRow, src core.CollectionSource, width int) ([]byte, string, time.Time, error) {
	if s.art == nil {
		return nil, "", time.Time{}, ErrNoArtwork
	}
	key, version := row.publicID(), row.stamp()
	titles, err := s.posterSampleFlights.Do(ctx, key, func(ctx context.Context) ([]core.Title, error) {
		now := s.now()
		s.mu.Lock()
		sample, cached := s.posterSamples[key]
		s.mu.Unlock()
		if cached && sample.build.Equal(version) && now.Before(sample.expires) {
			return sample.titles, nil
		}
		items, err := s.etherRowTitles(ctx, row.view(), nil)
		if err != nil {
			return nil, err
		}
		kind, _ := s.kindRegistry().Lookup(src.Kind)
		if source, ok := kind.(etherRowKind); ok && source.info.Personal && len(items) == 0 && s.cat != nil {
			var sample []core.Title
			for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
				page, err := s.cat.Browse(ctx, core.BrowseQuery{
					Filter: core.Filter{Type: typ}, Sort: core.SortPopularity, Desc: true, Limit: 12, NoTotal: true,
				})
				if err != nil {
					return nil, err
				}
				sample = append(sample, page.Items...)
			}
			items, err = s.FilterEtherRow(ctx, row.view(), nil, now, sample)
			if err != nil {
				return nil, err
			}
		}
		art := make([]core.Title, 0, min(len(items), 24))
		for _, t := range items[:min(len(items), 24)] {
			if !artwork.ValidPath(t.PosterPath) {
				t.PosterPath = ""
				if t.Key.IsPluginKey() && s.pluginMemberPoster != nil {
					t.PosterPath = s.pluginMemberPoster(ctx, t.Key)
				}
			}
			if !artwork.ValidPath(t.BackdropPath) {
				t.BackdropPath = ""
			}
			if t.PosterPath != "" || t.BackdropPath != "" {
				art = append(art, core.Title{PosterPath: t.PosterPath, BackdropPath: t.BackdropPath})
			}
		}
		s.mu.Lock()
		if s.posterSamples == nil {
			s.posterSamples = make(map[string]etherPosterSample)
		}
		if len(s.posterSamples) >= 256 {
			for id, old := range s.posterSamples {
				if !now.Before(old.expires) {
					delete(s.posterSamples, id)
				}
			}
			if len(s.posterSamples) >= 256 {
				for id := range s.posterSamples {
					delete(s.posterSamples, id)
					break
				}
			}
		}
		s.posterSamples[key] = etherPosterSample{art, version, now.Add(10 * time.Minute)}
		s.mu.Unlock()
		return art, nil
	})
	if err != nil {
		return nil, "", time.Time{}, err
	}
	req := artwork.PosterRequest{Title: row.spec.Name, Mode: row.spec.Artwork.Mode, Accent: row.spec.Artwork.Accent, Width: posterWidth(width), Subtitle: subtitleFor(row.spec, len(titles))}
	if req.Mode == "tmdb" {
		req.Mode = "auto"
	}
	for _, title := range titles {
		if title.PosterPath != "" && len(req.Posters) < 6 {
			req.Posters = append(req.Posters, title.PosterPath)
		}
		if artwork.ValidPath(title.BackdropPath) && len(req.Backdrops) < 3 {
			req.Backdrops = append(req.Backdrops, title.BackdropPath)
		}
	}
	data, ct, err := s.art.Poster(ctx, req)
	// Membership can rotate without an edit. Let HTTP revalidation use the
	// refreshed bytes rather than a Last-Modified date based on the spec.
	return data, ct, time.Time{}, err
}
