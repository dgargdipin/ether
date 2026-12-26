package plex

import (
	"context"
	"maps"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type homeLeafOrderKey struct{}

// homeEpisodeTallies are the episode counts of the shows on every hub of a
// Home screen. Each hub used to read its own shows, so the number of reads
// followed the number of hubs that held a show.
type homeEpisodeTallies struct {
	read   map[frontend.RatingKey]bool
	counts map[frontend.RatingKey]frontend.AiredEpisodeTally
}

// homeTallyShows lists the shows whose episode counts a Home card shows.
func (s *Server) homeTallyShows(titles []frontend.Title, skip func(frontend.RatingKey) bool) []frontend.RatingKey {
	var shows []frontend.RatingKey
	seen := make(map[frontend.RatingKey]bool)
	for _, title := range titles {
		show := titleShow(&title)
		if (title.Type != frontend.TypeShow && title.Type != frontend.TypeSeason) || show == 0 || seen[show] || skip(show) || s.isExpKindKey(title.Key) {
			continue
		}
		seen[show] = true
		shows = append(shows, show)
	}
	return shows
}

// prefetchHomeEpisodeTallies reads the counts for every hub of a Home
// screen in one statement. Hubs scoped to one owned library count only
// that library's episodes and still read their own.
func (s *Server) prefetchHomeEpisodeTallies(ctx context.Context, pr *Request, titles []frontend.Title) *homeEpisodeTallies {
	reader, ok := s.catalog().(frontend.AiredEpisodeTallyReader)
	if !ok || pr.User == nil || s.state() == nil {
		return nil
	}
	if _, owned := ownedLibrarySource(ctx); owned {
		return nil
	}
	shows := s.homeTallyShows(titles, func(frontend.RatingKey) bool { return false })
	if len(shows) == 0 {
		return nil
	}
	counts, err := reader.AiredEpisodeTallies(ctx, pr.User.ID, shows, s.now(), nil)
	if err != nil {
		// Each hub reads its own counts, and reports the failure, instead.
		return nil
	}
	read := make(map[frontend.RatingKey]bool, len(shows))
	for _, show := range shows {
		read[show] = true
	}
	return &homeEpisodeTallies{read: read, counts: counts}
}

func (s *Server) applyHomeLeafCounts(ctx context.Context, pr *Request, items []model.Metadata, titles []frontend.Title) bool {
	reader, ok := s.catalog().(frontend.AiredEpisodeTallyReader)
	if !ok {
		return false
	}
	order, _ := ctx.Value(homeLeafOrderKey{}).(episodeOrderView)
	shows := s.homeTallyShows(titles, func(show frontend.RatingKey) bool { return order.grouped[show] })
	_, owned := ownedLibrarySource(ctx)
	var canonical map[frontend.RatingKey]frontend.AiredEpisodeTally
	if page, ok := ctx.Value(hubTitlePageKey{}).(hubTitlePage); ok && page.homeTallies != nil && !owned {
		// The screen read these shows for every hub at once.
		canonical = make(map[frontend.RatingKey]frontend.AiredEpisodeTally, len(shows))
		var missing []frontend.RatingKey
		for _, show := range shows {
			if page.homeTallies.read[show] {
				canonical[show] = page.homeTallies.counts[show]
			} else {
				missing = append(missing, show)
			}
		}
		shows = missing
	}
	if len(shows) > 0 {
		var err error
		source, owned := ownedLibrarySource(ctx)
		var read map[frontend.RatingKey]frontend.AiredEpisodeTally
		if scoped, ok := reader.(frontend.OwnedHomeEpisodeTallies); owned && ok {
			read, err = scoped.HomeOwnedEpisodeTallies(ctx, source, pr.User.ID, shows)
		} else {
			read, err = reader.AiredEpisodeTallies(ctx, pr.User.ID, shows, s.now(), nil)
		}
		if canonical == nil {
			canonical = read
		} else {
			maps.Copy(canonical, read)
		}
		if err != nil {
			responseexpiry.Note(ctx, s.now())
			s.log.WarnContext(ctx, "read Home episode counts", "err", err)
			return true
		}
	}
	byKey := make(map[string]*model.Metadata, len(items))
	for i := range items {
		byKey[items[i].RatingKey] = &items[i]
	}
	for _, title := range titles {
		md := byKey[title.Key.String()]
		show := titleShow(&title)
		var seasons map[int]frontend.EpisodeTally
		if group, ok := order.homeGroups[show]; ok && order.grouped[show] {
			seasons = group.Counts
		} else {
			seasons = canonical[show].Seasons
		}
		if md == nil || len(seasons) == 0 && !owned {
			continue
		}
		count := frontend.EpisodeTally{}
		switch title.Type {
		case frontend.TypeSeason:
			count = seasons[title.Season]
		case frontend.TypeShow:
			var children int
			for season, tally := range seasons {
				if season > 0 {
					children++
					count.Aired += tally.Aired
					count.Played += tally.Played
				}
			}
			if owned {
				md.ChildCount = model.Ptr(children)
			}
		default:
			continue
		}
		md.LeafCount, md.ViewedLeafCount = model.Ptr(count.Aired), model.Ptr(count.Played)
	}
	return true
}
