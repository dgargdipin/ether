package catalog

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

// EnsureLocalMatchStored fills catalogue records needed by a committed local
// match. A read-through summary or a season missing its episodes does not
// satisfy this scan work.
func (c *Catalog) EnsureLocalMatchStored(ctx context.Context, key core.RatingKey) error {
	key, err := c.canonicalSourceKey(ctx, key)
	if err != nil {
		return err
	}
	if err := c.localMatchStored(ctx, key); !errors.Is(err, core.ErrNotFound) {
		return err
	}
	t, err := c.get(ctx, key)
	if err != nil {
		return err
	}
	return c.localMatchStored(ctx, t.Key)
}

func (c *Catalog) localMatchStored(ctx context.Context, key core.RatingKey) error {
	stored, err := c.loadByKey(ctx, key)
	if err != nil {
		return err
	}
	if key.Kind() == core.KindSeason && !key.Allocated() {
		if !stored.detail {
			return core.ErrNotFound
		}
		if stored.t.ChildCount > 0 {
			mirrored, err := c.seasonMirrored(ctx, key.TMDB(), key.Season(), stored.t.ChildCount)
			if err != nil {
				return err
			}
			if !mirrored {
				return core.ErrNotFound
			}
		}
	}
	return nil
}
