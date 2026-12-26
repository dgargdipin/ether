package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
)

type availabilityCatalog struct {
	*catalog.Catalog
	availability *availability.Service
	// Section pages that read this catalogue directly exclude held titles in SQL.
	stepAside *experience.StepAside
	app       *App
	protocol  core.Protocol
}

func (c *availabilityCatalog) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if c.protocol == "plex" && c.app != nil {
		return c.app.plexCatalogueTitle(ctx, key)
	}
	return c.Catalog.Get(ctx, key)
}

func (c *availabilityCatalog) Browse(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	var err error
	q.Filter, err = c.listingFilter(ctx, q.Filter)
	if err != nil {
		return core.Page{}, err
	}
	if q.PlaylistSource != nil {
		source := *q.PlaylistSource
		source.Filter, err = c.listingFilter(ctx, source.Filter)
		if err != nil {
			return core.Page{}, err
		}
		q.PlaylistSource = &source
	}
	if q.Filter.Type == core.TypeEpisode || q.PlaylistSource != nil && q.PlaylistSource.Filter.Type == core.TypeEpisode {
		ctx = core.WithPublishedAvailability(ctx)
	}
	return c.Catalog.Browse(ctx, q)
}

func (c *availabilityCatalog) listingFilter(ctx context.Context, f core.Filter) (core.Filter, error) {
	f, err := c.availability.PagingFilter(ctx, f)
	if err != nil {
		return f, err
	}
	f = c.withStepAside(ctx, f)
	if c.app == nil || (f.Type != core.TypeSeason && f.Type != core.TypeEpisode) {
		return f, nil
	}
	if uid := core.CatalogViewerID(ctx); uid > 0 && c.app.episodeorder != nil {
		hidden, err := c.app.episodeorder.HiddenSpecials(ctx, &core.User{ID: uid})
		if err != nil {
			return f, err
		}
		f.ExcludeKeys = append(append([]core.RatingKey(nil), f.ExcludeKeys...), hidden...)
	}
	f.IndexedSeasons, _, err = (surfaceViewerPolicy{app: c.app}).IndexedSeasonFilter(ctx)
	return f, err
}

// The mixed surfaces have separate movie and episode predicates. Prepare
// each one before the catalogue chooses the matching stream.
func (c *availabilityCatalog) activityFilters(ctx context.Context, f core.Filter, movies, episodes bool) (core.Filter, error) {
	base := f
	base.MovieFilter, base.EpisodeFilter = nil, nil
	add := func(typ core.MediaType, override *core.Filter) (*core.Filter, error) {
		filter := base
		if override != nil {
			filter = *override
		}
		filter.Type = typ
		filter.MovieFilter, filter.EpisodeFilter = nil, nil
		filter, err := c.listingFilter(ctx, filter)
		return &filter, err
	}
	var err error
	if movies {
		f.MovieFilter, err = add(core.TypeMovie, f.MovieFilter)
		if err != nil {
			return f, err
		}
	}
	if episodes {
		f.EpisodeFilter, err = add(core.TypeEpisode, f.EpisodeFilter)
	}
	return f, err
}

func (c *availabilityCatalog) RecentPage(ctx context.Context, q core.BrowseQuery, kinds []core.MediaType) (core.Page, error) {
	var movies, episodes bool
	for _, kind := range kinds {
		movies = movies || kind == core.TypeMovie
		episodes = episodes || kind == core.TypeEpisode
	}
	filter, err := c.activityFilters(ctx, q.Filter, movies, episodes)
	if err != nil {
		return core.Page{}, err
	}
	q.Filter = filter
	return c.Catalog.RecentPage(core.WithPublishedAvailability(ctx), q, kinds)
}

func (c *availabilityCatalog) OnDeckPageSince(ctx context.Context, uid int64, offset, limit int, f core.Filter, episodesOnly bool, since time.Time) (core.WatchPage, error) {
	// The catalogue tests both watch-row types when choosing each entity's
	// anchor, even if the final deck is limited to one type.
	f, err := c.activityFilters(ctx, f, true, true)
	if err != nil {
		return core.WatchPage{}, err
	}
	return c.Catalog.OnDeckPageSince(core.WithPublishedAvailability(ctx), uid, offset, limit, f, episodesOnly, since)
}

// withStepAside excludes titles held on matching servers while keeping what
// the viewer is currently playing on Ether.
func (c *availabilityCatalog) withStepAside(ctx context.Context, f core.Filter) core.Filter {
	if c.app != nil {
		return c.app.mediaServerFilter(ctx, f, c.stepAside, c.protocol)
	}
	return f
}

// BrowseAvailabilityInSQL marks pages whose availability decision was applied
// before counting and pagination.
func (c *availabilityCatalog) BrowseAvailabilityInSQL() bool { return true }
func (c *availabilityCatalog) Facet(ctx context.Context, t core.MediaType, facet string) ([]core.FacetValue, error) {
	return c.FacetFilter(ctx, core.Filter{Type: t}, facet)
}
func (c *availabilityCatalog) FacetFilter(ctx context.Context, f core.Filter, facet string) ([]core.FacetValue, error) {
	f, err := c.listingFilter(ctx, f)
	if err != nil {
		return nil, err
	}
	// Facet counts (the first-letter jump bar above all) must count the same
	// titles the page lists, or Plex apps jump to the wrong offset.
	return c.Catalog.FacetFilter(ctx, f, facet)
}
func (c *availabilityCatalog) Children(ctx context.Context, k core.RatingKey) ([]core.Title, error) {
	ts, e := c.Catalog.Children(ctx, k)
	if e != nil {
		return nil, e
	}
	return c.stepAside.FilterTV(ctx, c.availability.FilterDiscovery(ctx, c.Catalog.FilterVisibility(ctx, ts))), nil
}

// SeasonChildrenForDisplay keeps the episode rows for the explicit season
// view. The renderer applies the release gate when choosing playable media.
func (c *availabilityCatalog) SeasonChildrenForDisplay(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	items, err := c.Catalog.Children(ctx, key)
	if err != nil {
		return nil, err
	}
	return c.stepAside.FilterTV(ctx, c.Catalog.FilterVisibility(ctx, items)), nil
}

func (c *availabilityCatalog) GatedEpisodes(ctx context.Context, episodes []core.Title) []core.Title {
	waiting := c.availability.GatedEpisodes(ctx, episodes)
	return c.stepAside.FilterTV(ctx, c.Catalog.FilterVisibility(ctx, waiting))
}

func (c *availabilityCatalog) Grandchildren(ctx context.Context, k core.RatingKey) ([]core.Title, error) {
	ts, e := c.Catalog.Grandchildren(ctx, k)
	if e != nil {
		return nil, e
	}
	return c.stepAside.FilterTV(ctx, c.availability.FilterDiscovery(ctx, c.Catalog.FilterVisibility(ctx, ts))), nil
}
func (c *availabilityCatalog) Search(ctx context.Context, q string, types []core.MediaType, n int) ([]core.Title, error) {
	gf, err := c.availability.PagingFilter(ctx, core.Filter{})
	if err != nil {
		return nil, err
	}
	ts, e := c.Catalog.Search(catalog.WithGateFilter(ctx, gf), q, types, n)
	if e != nil {
		return nil, e
	}
	return c.stepAside.FilterAvailable(ctx, c.availability.FilterDiscovery(ctx, c.Catalog.FilterVisibility(ctx, ts))), nil
}
func (c *availabilityCatalog) PeopleTitles(ctx context.Context, viewer *core.User, q string, n int) ([]core.Title, error) {
	gf, err := c.availability.PagingFilter(ctx, core.Filter{})
	if err != nil {
		return nil, err
	}
	ts, e := c.Catalog.PeopleTitles(catalog.WithGateFilter(ctx, gf), viewer, q, n)
	if e != nil {
		return nil, e
	}
	return c.stepAside.FilterAvailable(ctx, c.availability.FilterDiscovery(ctx, c.Catalog.FilterVisibility(ctx, ts))), nil
}

func (c *availabilityCatalog) PersonCreditTitles(ctx context.Context, persons []int64, types []core.MediaType, limit int, facts core.TitleFacts) (map[int64][]core.PersonCredit, map[core.RatingKey]core.Title, error) {
	if core.PublishedAvailability(ctx) && core.SearchMemoFrom(ctx) != nil {
		filter, err := c.availability.PagingFilter(ctx, core.Filter{Type: core.TypeShow})
		if err != nil {
			return nil, nil, err
		}
		ctx = catalog.WithGateFilter(ctx, filter)
	}
	return c.Catalog.PersonCreditTitles(ctx, persons, types, limit, facts)
}

// LeafPage applies the same viewer and availability filter used by the
// section episode listing before reading a canonical item page.
func (c *availabilityCatalog) LeafPage(ctx context.Context, parent core.Title, f core.Filter, offset, limit int) (core.Page, bool, error) {
	f.Type = core.TypeEpisode
	f, err := c.listingFilter(ctx, f)
	if err != nil {
		return core.Page{}, true, err
	}
	return c.Catalog.LeafPage(core.WithPublishedAvailability(ctx), parent, f, offset, limit)
}

func (c *availabilityCatalog) YearFacets(ctx context.Context, f core.Filter, facet string) ([]core.FacetValue, error) {
	f, err := c.listingFilter(ctx, f)
	if err != nil {
		return nil, err
	}
	return c.Catalog.YearFacets(ctx, f, facet)
}

func (c *availabilityCatalog) LibraryFacetCollections(ctx context.Context, q core.CatalogFacetCollectionsQuery) (core.CatalogFacetCollectionsPage, error) {
	filter, err := c.listingFilter(ctx, q.Filter)
	if err != nil {
		return core.CatalogFacetCollectionsPage{}, err
	}
	q.Filter = filter
	return c.Catalog.LibraryFacetCollections(ctx, q)
}

func (c *availabilityCatalog) LibraryFacetPeople(ctx context.Context, q core.CatalogFacetPeopleQuery) (core.CatalogFacetPeoplePage, error) {
	filter, err := c.listingFilter(ctx, q.Filter)
	if err != nil {
		return core.CatalogFacetPeoplePage{}, err
	}
	q.Filter = filter
	return c.Catalog.LibraryFacetPeople(ctx, q)
}

func (c *availabilityCatalog) StaticMoviePlaylistPage(ctx context.Context, userID int64, key core.RatingKey, f core.Filter, offset, limit int) (core.Page, bool, error) {
	f.Type = core.TypeMovie
	f, err := c.listingFilter(ctx, f)
	if err != nil {
		return core.Page{}, true, err
	}
	return c.Catalog.StaticMoviePlaylistPage(ctx, userID, key, f, offset, limit)
}
