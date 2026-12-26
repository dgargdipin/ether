package catalog

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// Publication is detached from any one viewer and stops with the catalogue.
func (c *Catalog) publicationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	bg, cancel := c.publicationLifecycleContext(ctx)
	// The two minutes bound its provider requests, not its writes.
	timed, stop := withProviderBudget(bg, 2*time.Minute)
	return timed, func() {
		stop()
		cancel()
	}
}

// shutdownContext detaches ctx from caller cancellation while preserving its
// values (database pool routing and query stats), cancelling only on Close.
func (c *Catalog) shutdownContext(ctx context.Context) (context.Context, context.CancelFunc) {
	c.backgroundMu.Lock()
	if c.publicationLifecycle == nil {
		c.publicationLifecycle, c.stopPublications = context.WithCancel(context.Background())
		if c.closed {
			c.stopPublications()
		}
	}
	lifecycle := c.publicationLifecycle
	c.backgroundMu.Unlock()

	values := context.WithValue(context.WithoutCancel(ctx), providerBudgetKey{}, nil)
	bg, cancel := context.WithCancel(values)
	stop := context.AfterFunc(lifecycle, cancel)
	return bg, func() {
		stop()
		cancel()
	}
}

func (c *Catalog) publicationLifecycleContext(ctx context.Context) (context.Context, context.CancelFunc) {
	bg := store.WithoutCatalogueRead(store.DetachQueryStats(reqmemo.With(context.WithoutCancel(ctx))))
	bg = core.WithoutPublicationWaitScope(bg)
	bg = context.WithValue(bg, hydrationPublicationKey{}, nil)
	bg = context.WithValue(bg, detachedOrderPublicationKey{}, false)
	return c.shutdownContext(bg)
}

// beginBackground admits detached work while the catalogue still owns access
// to its database. The caller must call background.Done after all store use.
func (c *Catalog) beginBackground() bool {
	c.backgroundMu.Lock()
	defer c.backgroundMu.Unlock()
	if c.closed {
		return false
	}
	c.background.Add()
	return true
}

// BackgroundIdle returns a signal for all admitted detached catalogue work,
// including writes that publish a new catalogue generation.
func (c *Catalog) BackgroundIdle() <-chan struct{} { return c.background.Idle() }

// Close waits for detached catalogue work to release the caller-owned store.
// The caller first cancels and joins the catalogue's periodic workers.
func (c *Catalog) Close() {
	c.backgroundMu.Lock()
	c.closed = true
	if c.stopPublications != nil {
		c.stopPublications()
	}
	c.backgroundMu.Unlock()
	if idle := c.BackgroundIdle(); idle != nil {
		<-idle
	}
}
