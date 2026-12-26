package personalize

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// catalogue is what this build reads titles from.
func (b *builder) catalogue() core.Catalog {
	if b.stored && b.e.catalog != nil {
		return storedCatalog{b.e.catalog}
	}
	return b.e.catalog
}

// storedCatalog answers from what Ether has. It asks no provider, starts no
// refresh, writes nothing and waits for nobody who does. Of the catalogue's
// optional readers it has only those that keep to that.
type storedCatalog struct{ from core.Catalog }

var _ core.Catalog = storedCatalog{}

func (c storedCatalog) Browse(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	return c.from.Browse(core.WithLocalResponse(ctx), q)
}

// List has the stored trends while they are recent enough to be called that.
func (c storedCatalog) List(ctx context.Context, list string, t core.MediaType, limit int) ([]core.Title, error) {
	source, ok := c.from.(interface {
		CachedTrend(context.Context, string, core.MediaType) ([]core.Title, error)
	})
	if !ok || list != "trending_day" && list != "trending_week" {
		return nil, nil
	}
	titles, err := source.CachedTrend(core.WithLocalResponse(ctx), list, t)
	return titles[:min(len(titles), limit)], err
}

func (c storedCatalog) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	source, ok := c.from.(interface {
		CachedGetMany(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	})
	if !ok {
		return nil, core.ErrNotFound
	}
	titles, err := source.CachedGetMany(core.WithLocalResponse(ctx), []core.RatingKey{key})
	if err != nil {
		return nil, err
	}
	if title, ok := titles[key]; ok {
		return &title, nil
	}
	return nil, core.ErrNotFound
}

func (c storedCatalog) PreloadStored(ctx context.Context, keys []core.RatingKey) {
	preloadTitles(ctx, c.from, keys)
}

func (c storedCatalog) ShowTrajectories(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey]core.ShowTrajectory, error) {
	if source, ok := c.from.(trajectorySource); ok {
		return source.ShowTrajectories(core.WithLocalResponse(ctx), shows)
	}
	return nil, core.ErrNotAvailable
}

func (storedCatalog) Children(context.Context, core.RatingKey) ([]core.Title, error) {
	return nil, core.ErrNotAvailable
}

func (storedCatalog) Grandchildren(context.Context, core.RatingKey) ([]core.Title, error) {
	return nil, core.ErrNotAvailable
}

func (storedCatalog) Search(context.Context, string, []core.MediaType, int) ([]core.Title, error) {
	return nil, core.ErrNotAvailable
}

func (storedCatalog) Similar(context.Context, core.RatingKey, int) ([]core.Title, error) {
	return nil, nil
}

func (storedCatalog) Collection(context.Context, int64) (string, []core.Title, error) {
	return "", nil, core.ErrNotAvailable
}

func (storedCatalog) Facet(context.Context, core.MediaType, string) ([]core.FacetValue, error) {
	return nil, core.ErrNotAvailable
}

func (storedCatalog) NextEpisode(context.Context, core.RatingKey) (*core.Title, error) {
	return nil, core.ErrNotFound
}

func (storedCatalog) ByExternalID(context.Context, string, string) (*core.Title, error) {
	return nil, core.ErrNotFound
}
