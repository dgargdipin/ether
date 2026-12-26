package collections

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// deferredWrites collects what a build stores while it evaluates (titles
// joined from a source, fetched air dates) when a read request evaluates.
// The detached saver stores exactly these, so the save never evaluates again.
type deferredWrites struct {
	mu     sync.Mutex
	titles []core.Title
	air    map[core.RatingKey]airRecord
}

type deferredWritesKey struct{}

func withDeferredWrites(ctx context.Context, d *deferredWrites) context.Context {
	return context.WithValue(ctx, deferredWritesKey{}, d)
}

func deferredWritesFrom(ctx context.Context) *deferredWrites {
	d, _ := ctx.Value(deferredWritesKey{}).(*deferredWrites)
	return d
}

func (d *deferredWrites) addTitles(titles []core.Title) {
	d.mu.Lock()
	d.titles = append(d.titles, titles...)
	d.mu.Unlock()
}

func (d *deferredWrites) addAir(k core.RatingKey, r airRecord) {
	d.mu.Lock()
	if d.air == nil {
		d.air = make(map[core.RatingKey]airRecord)
	}
	d.air[k] = r
	d.mu.Unlock()
}

// storeDeferred stores what a read request's evaluation deferred.
func (s *Service) storeDeferred(ctx context.Context, d *deferredWrites, builtAt time.Time) error {
	d.mu.Lock()
	titles, air := d.titles, d.air
	d.mu.Unlock()
	if len(titles) > 0 {
		if _, err := s.storeJoined(ctx, titles, builtAt); err != nil {
			return err
		}
	}
	for k, r := range air {
		if err := s.storeAirRecord(ctx, k, r); err != nil {
			return err
		}
	}
	return nil
}

// canStoreJoined reports whether storeJoined can store titles.
func (s *Service) canStoreJoined(titles []core.Title, now time.Time) error {
	if s.upserter != nil {
		return nil
	}
	for _, t := range titles {
		if !t.Released.IsZero() && t.Released.After(now) {
			return fmt.Errorf("collections: cannot store upcoming title %s", t.Key)
		}
	}
	return nil
}

// storeJoined makes source titles part of the browsable catalogue and
// returns them as the mirror now knows them.
func (s *Service) storeJoined(ctx context.Context, titles []core.Title, now time.Time) ([]core.Title, error) {
	if err := s.canStoreJoined(titles, now); err != nil {
		return nil, err
	}
	if s.upserter == nil {
		return titles, nil
	}
	if batch, ok := s.upserter.(interface {
		UpsertCollectionTitlesAt(context.Context, []core.Title, time.Time) error
	}); ok {
		if err := batch.UpsertCollectionTitlesAt(ctx, titles, now); err != nil {
			return nil, fmt.Errorf("collections: mirror source batch: %w", err)
		}
	} else if batch, ok := s.upserter.(interface {
		UpsertCollectionTitles(context.Context, []core.Title) error
	}); ok {
		if err := batch.UpsertCollectionTitles(ctx, titles); err != nil {
			return nil, fmt.Errorf("collections: mirror source batch: %w", err)
		}
	} else {
		for _, t := range titles {
			if err := s.upserter.UpsertTitle(ctx, t, t.IsReleased(now)); err != nil {
				return nil, fmt.Errorf("collections: store title %s: %w", t.Key, err)
			}
		}
	}
	// Reload so entries carry what the mirror knows (details fetched
	// earlier, content ratings) on top of the summary.
	keys := make([]core.RatingKey, len(titles))
	for i, t := range titles {
		keys[i] = t.Key
	}
	loaded, err := catalog.NewMirror(s.db, func() time.Time { return now }).TitlesIncludingFuture(ctx, keys)
	if err != nil {
		return nil, fmt.Errorf("collections: reload titles: %w", err)
	}
	if len(loaded) > 0 {
		return loaded, nil
	}
	return titles, nil
}

// readBuild answers a read request that meets a never-built collection
// without writing. It evaluates read-only, returns that result and hands the
// same evaluation to a detached saver that stores it as a background turn.
// Nobody waits on the save. Concurrent first opens share one evaluation and
// one save, and an open while the save runs reads the evaluated result.
func (s *Service) readBuild(ctx context.Context, row *specRow, viewerAirBuild bool) (*memberSet, error) {
	bk := buildKey{row.id, row.rawSpec}
	s.mu.Lock()
	ms := s.unsaved[bk]
	s.mu.Unlock()
	if ms != nil {
		return ms, nil
	}
	return s.readFlights.DoDetached(ctx, bk, func(ctx context.Context) (*memberSet, error) {
		ctx, cancel := context.WithTimeout(ctx, evaluationBudget(row.spec))
		defer cancel()
		pb, err := s.evaluateBuild(ctx, row, viewerAirBuild, &deferredWrites{})
		if err != nil {
			s.noteBuild(row, bk, nil, err, viewerAirBuild)
			return nil, err
		}
		ms := s.evaluatedMembers(pb)
		s.mu.Lock()
		if s.unsaved == nil {
			s.unsaved = make(map[buildKey]*memberSet)
		}
		s.unsaved[bk] = ms
		s.mu.Unlock()
		s.saveDetached(bk, pb, ms)
		return ms, nil
	})
}

// evaluatedMembers is the membership of an evaluated, unsaved build.
func (s *Service) evaluatedMembers(pb *pendingBuild) *memberSet {
	res := pb.res
	changedAt := pb.row.changedAt
	if pb.row.buildHash != res.hash {
		changedAt = pb.at
	}
	return &memberSet{keys: res.keys, personal: res.personal, personalX: res.personalX, unshared: res.unshared, spec: pb.row.spec,
		builtAt: pb.at, changedAt: changedAt, hash: res.hash, loadedAt: s.now(), partialBuild: res.partialList != ""}
}

// saveDetached stores pb as a background turn. A build of the same row
// already in flight stores its own evaluation instead.
func (s *Service) saveDetached(bk buildKey, pb *pendingBuild, evaluated *memberSet) {
	done := func() {
		s.mu.Lock()
		if s.unsaved[bk] == evaluated {
			delete(s.unsaved, bk)
		}
		s.mu.Unlock()
	}
	if !s.background.Start(func(parent context.Context) {
		defer done()
		ctx, cancel := context.WithTimeout(store.MaintenanceWrite(parent), evaluationBudget(pb.row.spec))
		defer cancel()
		_, err := s.flights.DoDetached(ctx, bk, func(ctx context.Context) (*buildFlightResult, error) {
			ms, err := s.storeBuild(ctx, pb)
			s.noteBuild(pb.row, bk, ms, err, false)
			return &buildFlightResult{members: ms}, err
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			s.log.Debug("collections: saving the first build failed", "id", pb.row.publicID(), "err", err)
		}
	}) {
		done()
	}
}
