package app

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/store"
)

// seedInitialHome persists first-run defaults before closing setup. The
// saved specs build through scheduled maintenance after the layout exists.
func (a *App) seedInitialHome(ctx context.Context) error {
	a.setupHomeMu.Lock()
	defer a.setupHomeMu.Unlock()
	if cfg := a.cfg.Read(); cfg.SetupComplete || cfg.Plex.SetupOwnerRetained {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	unlock, err := store.SessionLock(ctx, a.db, "initial-home-setup")
	if err != nil {
		return err
	}
	if unlock != nil {
		defer unlock()
	}
	if _, saved := a.personalize.Page(ctx, core.PageHome); saved {
		return nil
	}
	var ids []string
	if err := store.RetryWrite(ctx, 2*time.Second, func(attempt context.Context) error {
		var err error
		ids, err = a.collections.EnsureInitialHomeCollections(attempt)
		return err
	}); err != nil {
		return err
	}
	if err := a.personalize.SaveInitialHome(ctx, ids); err != nil {
		if errors.Is(err, personalize.ErrPageConflict) {
			return nil // An owner or another node already saved Home.
		}
		return err
	}
	// When maintenance is busy, its regular pass still sees the unbuilt specs.
	_, _ = a.requestMaintenance(ctx, collectionRefreshTask, false)
	return nil
}
