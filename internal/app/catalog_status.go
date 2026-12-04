package app

import (
	"context"
	"reflect"
	"time"
)

const (
	catalogStatusInterval = 5 * time.Second
	catalogStatusTimeout  = 5 * time.Second
)

func (a *App) catalogStatus(context.Context) any {
	if s := a.catalogStatusSnapshot.Load(); s != nil {
		return s
	}
	return nil
}

// refreshCatalogStatus keeps the previous sample if the read times out,
// including when Stats returned its fallback after the deadline.
func (a *App) refreshCatalogStatus(ctx context.Context) bool {
	s, err := a.catalog.Stats(ctx)
	if err != nil || ctx.Err() != nil {
		return false
	}
	if prev := a.catalogStatusSnapshot.Load(); prev != nil && reflect.DeepEqual(*prev, s) {
		return false
	}
	a.catalogStatusSnapshot.Store(&s)
	return true
}

// startCatalogStatus runs one sampler for this console. The tally read can
// grow with the pending deltas and future releases, so dashboard requests
// only read the published snapshot.
func (a *App) startCatalogStatus() {
	ctx, stop := context.WithCancel(a.catalogJobs)
	done := make(chan struct{})
	a.closers = append(a.closers, func() {
		stop()
		<-done
	})
	go func() {
		defer close(done)
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			readCtx, cancel := context.WithTimeout(ctx, catalogStatusTimeout)
			changed := a.refreshCatalogStatus(readCtx)
			cancel()
			if changed && a.streamRT != nil && a.streamRT.Subscribers() > 0 {
				a.streamRT.PublishDashboard(ctx)
			}
			timer.Reset(catalogStatusInterval)
		}
	}()
}
