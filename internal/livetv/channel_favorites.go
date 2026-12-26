package livetv

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/favorites"
)

func (s *Service) ChannelFavorites(ctx context.Context, viewer *core.User) (map[string]bool, error) {
	if viewer == nil || viewer.ID <= 0 {
		return nil, nil
	}
	ids, err := favorites.ChannelIDs(ctx, s.o.DB, viewer.ID, 0)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}
