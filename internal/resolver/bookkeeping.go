package resolver

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type requestBookkeepingKey struct{}

type bookkeepingContext struct {
	context.Context
	values context.Context
}

func (c bookkeepingContext) Value(key any) any {
	if v := c.Context.Value(key); v != nil {
		return v
	}
	return c.values.Value(key)
}

func (s *Service) observeSearchResults(ctx context.Context, title *core.Title, results []core.Release) {
	if s.persistSearch != nil {
		releases := slices.Clone(results)
		// Once an observation commits, a later timeout cannot send it back to
		// the front of a potentially large indexer answer.
		s.persistWrite(ctx, func(ctx context.Context) error {
			purpose := core.IndexerPurpose(ctx)
			if !core.UnattendedIndexerSearch(ctx) && (core.ExplicitPlay(ctx) ||
				purpose == core.IndexerPurposePlayback || purpose == core.IndexerPurposeConsole || purpose == core.IndexerPurposeDetail) {
				return s.persistSearch(ctx, title, releases)
			}
			for len(releases) != 0 {
				if err := s.persistSearch(ctx, title, releases[:1]); err != nil {
					return err
				}
				releases = releases[1:]
			}
			return nil
		})
	}
	if s.searchObserved != nil {
		observed := slices.Clone(results)
		s.persistBookkeeping(ctx, func(ctx context.Context) { s.searchObserved(ctx, title, observed) })
	}
}

type bookkeepingJob struct {
	write   func(context.Context) error
	history []historyWork
	choice  bool
	// keep marks a write that is never displaced from a full queue (a
	// title's release set: one queued job per title at most).
	keep bool
}

// units weighs a job in the queue bound; a stored search weighs by its size.
func (j bookkeepingJob) units() int {
	n := 0
	for _, h := range j.history {
		n++
		if !h.skipSearch {
			n += len(h.trace.Candidates) / historySearchUnit
		}
	}
	return max(1, n)
}

// backgroundOnly reports a job of background search rows only, a write
// stream full search history added.
func (j bookkeepingJob) backgroundOnly() bool {
	return len(j.history) > 0 && !slices.ContainsFunc(j.history, func(h historyWork) bool { return !h.trace.Speculative })
}

func (j bookkeepingJob) withoutSearch() bookkeepingJob {
	j.history = slices.Clone(j.history)
	for i := range j.history {
		j.history[i].skipSearch = true
	}
	return j
}

// Client admission must not wait for optional evidence/history writes behind
// the catalog's SQLite writer. Keep a bounded queue and one lazy worker; idle
// resolvers have no worker. Memory state is updated before enqueuing persistence.
func (s *Service) persistBookkeeping(ctx context.Context, write func(context.Context)) {
	s.persistWrite(ctx, func(ctx context.Context) error {
		write(ctx)
		return nil
	})
}

func (s *Service) persistWrite(ctx context.Context, write func(context.Context) error) {
	s.enqueueBookkeeping(ctx, write, false)
}

func (s *Service) observeReleaseSearch(ctx context.Context, title *core.Title, releases []core.Release) {
	if len(releases) != 0 {
		s.observeSearchResults(ctx, title, releases)
	}
}

// A full optional-bookkeeping queue must not discard the selected release.
func (s *Service) persistChoice(ctx context.Context, write func(context.Context) error) {
	s.enqueueBookkeeping(ctx, write, true)
}

func (s *Service) enqueueBookkeeping(ctx context.Context, write func(context.Context) error, choice bool) {
	if foreground, _ := ctx.Value(requestBookkeepingKey{}).(bool); !foreground || s.db == nil {
		if err := write(ctx); err != nil {
			s.log.Debug("resolver bookkeeping write", "err", err)
		}
		return
	}
	values := store.DetachQueryStats(context.WithValue(context.WithoutCancel(ctx), requestBookkeepingKey{}, false))
	s.queueBookkeeping(bookkeepingJob{write: func(attempt context.Context) error {
		return write(bookkeepingContext{Context: attempt, values: values})
	}, choice: choice})
}

func (s *Service) queueBookkeeping(job bookkeepingJob) {
	s.bgMu.Lock()
	if s.bgClosed {
		s.bgMu.Unlock()
		return
	}
	const limit = 256
	units := job.units()
	for s.bookkeepingSize+units > limit && len(s.bookkeeping) > 0 {
		// Prefer to replace old diagnostics before a selected release.
		// A kept write is never replaced.
		index := slices.IndexFunc(s.bookkeeping, func(pending bookkeepingJob) bool { return !pending.keep })
		if index < 0 {
			break
		}
		if !job.choice {
			index = slices.IndexFunc(s.bookkeeping, func(pending bookkeepingJob) bool { return !pending.choice && !pending.keep })
			// What full search history adds never displaces a selected
			// release: a background row is dropped, a stored search is shed
			// down to the history row older versions wrote. Other writes keep
			// replacing the oldest selected release, as before.
			switch {
			case index >= 0:
			case job.backgroundOnly():
				s.historyDropped.Add(int64(len(job.history)))
				s.bgMu.Unlock()
				s.log.Warn("resolver bookkeeping queue full of selected releases; dropped a background search", "capacity", limit)
				return
			case units > max(1, len(job.history)):
				job = job.withoutSearch()
				units = job.units()
				continue
			default:
				index = slices.IndexFunc(s.bookkeeping, func(pending bookkeepingJob) bool { return !pending.keep })
			}
		}
		s.bookkeepingSize -= s.bookkeeping[index].units()
		s.historyDropped.Add(int64(len(s.bookkeeping[index].history)))
		copy(s.bookkeeping[index:], s.bookkeeping[index+1:])
		s.bookkeeping[len(s.bookkeeping)-1] = bookkeepingJob{}
		s.bookkeeping = s.bookkeeping[:len(s.bookkeeping)-1]
		s.log.Warn("resolver bookkeeping queue full; replaced an older write", "capacity", limit)
	}
	s.bookkeepingSize += units
	if len(job.history) != 0 && len(s.bookkeeping) != 0 {
		tail := &s.bookkeeping[len(s.bookkeeping)-1]
		const historyBatchSize = 8
		if len(tail.history) > 0 && len(tail.history)+len(job.history) <= historyBatchSize {
			tail.history = append(tail.history, job.history...)
			s.bgMu.Unlock()
			return
		}
	}
	s.bookkeeping = append(s.bookkeeping, job)
	if s.bookkeepingRunning {
		s.bgMu.Unlock()
		return
	}
	s.bookkeepingRunning = true
	s.bookkeepingIdle = make(chan struct{})
	s.bgWG.Add(1)
	s.bgMu.Unlock()
	go func() {
		defer s.bgWG.Done()
		for {
			s.bgMu.Lock()
			if s.bookkeepingCtx.Err() != nil || len(s.bookkeeping) == 0 {
				s.bookkeeping = nil
				s.bookkeepingSize = 0
				s.bookkeepingRunning = false
				close(s.bookkeepingIdle)
				s.bgMu.Unlock()
				return
			}
			next := s.bookkeeping[0]
			s.bookkeepingSize -= next.units()
			s.bookkeeping[0] = bookkeepingJob{}
			s.bookkeeping = s.bookkeeping[1:]
			s.bgMu.Unlock()
			write := next.write
			if len(next.history) != 0 {
				write = func(ctx context.Context) error { return s.writeHistory(ctx, next.history) }
			}
			if err := store.RetryWrite(s.bookkeepingCtx, 2*time.Second, write); err != nil {
				s.historyDropped.Add(int64(len(next.history)))
				s.log.Warn("resolver bookkeeping write unfinished", "err", err)
			}
		}
	}()
}

// flushBookkeeping is a deterministic barrier for evidence readers in tests.
// It waits for the current queue to drain, without joining unrelated discovery.
func (s *Service) flushBookkeeping(ctx context.Context) error {
	s.bgMu.Lock()
	idle := s.bookkeepingIdle
	s.bgMu.Unlock()
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
