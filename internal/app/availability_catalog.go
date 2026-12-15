package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
)

// Keep optional catalogue contracts by embedding the concrete catalogue. The
// admin mirror and feed matcher still use the unfiltered catalogue.
type availabilityCatalog struct {
	*catalog.Catalog
	availability *availability.Service
	// Section pages that read this catalogue directly exclude held titles in SQL.
	stepAside *experience.StepAside
	app       *App
	protocol  core.Protocol
}

func (c *availabilityCatalog) Browse(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	var err error
	if q.PlaylistSource != nil {
		source := *q.PlaylistSource
		source.Filter, err = c.availability.PagingFilter(ctx, source.Filter)
		if err != nil {
			return core.Page{}, err
		}
		q.PlaylistSource = &source
	}
	q.Filter, err = c.availability.PagingFilter(ctx, q.Filter)
	if err != nil {
		return core.Page{}, err
	}
	q.Filter = c.withStepAside(ctx, q.Filter)
	if q.Filter.Type == core.TypeEpisode && c.app != nil && c.app.episodeorder != nil {
		if uid := core.CatalogViewerID(ctx); uid > 0 {
			hidden, err := c.app.episodeorder.HiddenSpecials(ctx, &core.User{ID: uid})
			if err != nil {
				return core.Page{}, err
			}
			q.Filter.ExcludeKeys = append(append([]core.RatingKey(nil), q.Filter.ExcludeKeys...), hidden...)
		}
		ctx = core.WithPublishedAvailability(ctx)
	}
	return c.Catalog.Browse(ctx, q)
}

// withStepAside excludes titles held on matching servers while keeping what
// the viewer has in progress on Ether.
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
	f, err := c.availability.PagingFilter(ctx, f)
	if err != nil {
		return nil, err
	}
	// Facet counts (the first-letter jump bar above all) must count the same
	// titles the page lists, or Plex apps jump to the wrong offset.
	f = c.withStepAside(ctx, f)
	return c.Catalog.FacetFilter(ctx, f, facet)
}
func (c *availabilityCatalog) Children(ctx context.Context, k core.RatingKey) ([]core.Title, error) {
	ts, e := c.Catalog.Children(ctx, k)
	if e != nil {
		return nil, e
	}
	return c.stepAside.FilterTV(ctx, c.availability.FilterDiscovery(ctx, c.Catalog.FilterVisibility(ctx, ts))), nil
}

func (c *availabilityCatalog) GatedEpisodes(ctx context.Context, episodes []core.Title) []core.Title {
	available := c.availability.FilterDiscovery(core.WithPublishedAvailability(ctx), episodes)
	if len(available) == len(episodes) {
		return nil
	}
	seen := make(map[core.RatingKey]bool, len(available))
	for _, ep := range available {
		seen[ep.Key] = true
	}
	var waiting []core.Title
	for _, ep := range episodes {
		if !seen[ep.Key] {
			waiting = append(waiting, ep)
		}
	}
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
	return c.stepAside.FilterTV(ctx, c.availability.FilterDiscovery(ctx, c.Catalog.FilterVisibility(ctx, ts))), nil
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
	return c.stepAside.FilterTV(ctx, c.availability.FilterDiscovery(ctx, c.Catalog.FilterVisibility(ctx, ts))), nil
}
