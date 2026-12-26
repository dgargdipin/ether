package animemap

import (
	"maps"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

type animeTitleKey struct {
	db string
	id int64
}

type animeTitle struct {
	ids core.IDs
	typ core.MediaType
}

// WarmTitleCache loads any existing disk snapshot without refreshing the feeds.
// The app calls it in the background so title search can read the index directly.
func (s *Service) WarmTitleCache() {
	s.cachedIndex()
}

// TitleIDsCached returns an unambiguous title from the published snapshot.
// Before the snapshot is ready it returns a miss without waiting for disk,
// index construction or a feed refresh.
func (s *Service) TitleIDsCached(db string, id int64) (core.IDs, core.MediaType, bool) {
	if idx := s.idx.Load(); idx != nil {
		title, ok := idx.titles[animeTitleKey{db, id}]
		return title.ids, title.typ, ok
	}
	return core.IDs{}, "", false
}

func (idx *index) buildTitleIDs() {
	type candidates struct{ movie, show, tvdb int64 }
	byAnimeID := make(map[animeTitleKey]candidates)
	collect := func(buckets map[int64][]entry, slot func(*candidates) *int64) {
		for title, entries := range buckets {
			if title <= 0 || title >= core.AllocatedTitleBase {
				continue
			}
			for _, e := range entries {
				for db, id := range e.IDs {
					key := animeTitleKey{db, id}
					group := byAnimeID[key]
					switch value := slot(&group); {
					case *value == 0:
						*value = title
					case *value != title:
						*value = -1
					}
					byAnimeID[key] = group
				}
			}
		}
	}
	collect(idx.movies, func(c *candidates) *int64 { return &c.movie })
	collect(idx.shows, func(c *candidates) *int64 { return &c.show })
	collect(idx.tvdbShows, func(c *candidates) *int64 { return &c.tvdb })

	idx.titles = make(map[animeTitleKey]animeTitle, len(byAnimeID))
	for key, c := range byAnimeID {
		switch {
		case c.movie > 0 && c.show == 0 && c.tvdb == 0:
			idx.titles[key] = animeTitle{core.IDs{TMDB: c.movie}, core.TypeMovie}
		case c.movie == 0 && c.show > 0 && c.tvdb >= 0:
			if c.tvdb == 0 || linkedShow(key, idx.shows[c.show], idx.tvdbShows[c.tvdb]) {
				idx.titles[key] = animeTitle{core.IDs{TMDB: c.show}, core.TypeShow}
			}
		case c.movie == 0 && c.show == 0 && c.tvdb > 0:
			idx.titles[key] = animeTitle{core.IDs{TVDB: c.tvdb}, core.TypeShow}
		}
	}
}

// A show entry is copied into both provider buckets when a record links
// them. The TVDB copy uses different Season/Offset fields, so compare the
// fields retained by both copies, including in older disk snapshots.
func linkedShow(key animeTitleKey, tmdbEntries, tvdbEntries []entry) bool {
	for _, tmdb := range tmdbEntries {
		if tmdb.IDs[key.db] != key.id {
			continue
		}
		for _, tvdb := range tvdbEntries {
			if tmdb.recordID != 0 {
				if tmdb.recordID == tvdb.recordID {
					return true
				}
				continue
			}
			if tmdb.Fribb == tvdb.Fribb && tmdb.Kind == tvdb.Kind &&
				tmdb.TVDBSeason == tvdb.TVDBSeason && tmdb.TVDBOffset == tvdb.TVDBOffset &&
				tmdb.EpisodeCount == tvdb.EpisodeCount && maps.Equal(tmdb.IDs, tvdb.IDs) &&
				slices.Equal(tmdb.Names, tvdb.Names) {
				return true
			}
		}
	}
	return false
}
