package livetv

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const vodIndexerName = core.XtreamVODIndexerID

func includesIndexer(ctx context.Context, opts core.IndexerSearchOptions, id, name string) bool {
	contains := func(filters []string) bool {
		for _, filter := range filters {
			filter = strings.TrimSpace(filter)
			if strings.EqualFold(id, filter) || strings.EqualFold(name, filter) {
				return true
			}
		}
		return false
	}
	restricted := false
	for _, filter := range opts.OnlyIndexers {
		restricted = restricted || strings.TrimSpace(filter) != ""
	}
	return !core.IndexerSkipped(ctx, id) && !contains(opts.SkipIndexers) &&
		(!restricted || contains(opts.OnlyIndexers))
}

func (v *VODIndexer) vodForSearch(ctx context.Context, req core.SearchRequest, opts core.IndexerSearchOptions) *Service {
	if core.KeepWork(ctx) || req.AttachedOnly || (req.IDs.TMDB <= 0 && req.Year <= 0) ||
		!includesIndexer(ctx, opts, vodIndexerName, vodIndexerName) {
		return nil
	}
	return v.Service()
}

type vodSearchAnswer struct {
	result core.IndexerSearchResult
	err    error
}

func (v *VODIndexer) mergeVOD(ctx context.Context, inner, vod vodSearchAnswer, configured bool) vodSearchAnswer {
	result := core.IndexerSearchResult{
		Releases: append(append([]core.Release(nil), inner.result.Releases...), vod.result.Releases...),
		Indexers: append(append([]core.IndexerSearchStatus(nil), inner.result.Indexers...), vod.result.Indexers...),
		Pending:  append(append([]core.IndexerRef(nil), inner.result.Pending...), vod.result.Pending...),
	}
	err := inner.err
	if vod.err != nil {
		err = vod.err
	}
	if len(result.Releases) > 0 {
		if err != nil {
			core.NoteSearchIncomplete(ctx)
		}
		err = nil
	} else if vod.err == nil && configured && (errors.Is(err, core.ErrNoSources) || errors.Is(err, core.ErrNoTorrentSources)) {
		err = nil
	}
	return vodSearchAnswer{result, err}
}

func (v *VODIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return v.SearchWith(ctx, req, nil)
}

func (v *VODIndexer) searchInner(ctx context.Context, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	if streaming, ok := v.Inner.(core.StreamingIndexer); ok {
		return streaming.SearchWith(ctx, req, arrived)
	}
	releases, err := v.Inner.Search(ctx, req)
	if arrived != nil && len(releases) > 0 {
		arrived(releases)
	}
	return releases, err
}

func (v *VODIndexer) SearchWith(ctx context.Context, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	// Preserve the wrapper's callback and cancellation contract even when
	// this request has no eligible VOD target.
	if arrived != nil {
		callback := arrived
		var mu sync.Mutex
		arrived = func(batch []core.Release) {
			mu.Lock()
			defer mu.Unlock()
			callback(batch)
		}
	}
	s := v.vodForSearch(ctx, req, core.IndexerSearchOptions{})
	if s == nil {
		core.ObserveIndexerStatus(ctx, core.IndexerSearchStatus{
			IndexerID: vodIndexerName, Indexer: vodIndexerName, Status: core.IndexerStatusSkipped,
		})
		releases, err := v.searchInner(ctx, req, arrived)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return releases, err
	}
	done := make(chan vodSearchAnswer, 1)
	go func() {
		started := time.Now()
		vodCtx, coverage := core.WithSearchCoverage(ctx)
		releases, err := s.searchVOD(vodCtx, req, arrived)
		core.ObserveIndexerStatus(ctx, vodSearchStatus(releases, err, time.Since(started), coverage.Incomplete()))
		done <- vodSearchAnswer{core.IndexerSearchResult{Releases: releases}, err}
	}()
	releases, err := v.searchInner(ctx, req, arrived)
	inner := vodSearchAnswer{core.IndexerSearchResult{Releases: releases}, err}
	vod := <-done
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	configured := (errors.Is(err, core.ErrNoSources) || errors.Is(err, core.ErrNoTorrentSources)) && v.hasVOD()
	answer := v.mergeVOD(ctx, inner, vod, configured)
	return answer.result.Releases, answer.err
}

func vodSearchStatus(releases []core.Release, err error, duration time.Duration, partial bool) core.IndexerSearchStatus {
	status := core.IndexerSearchStatus{
		IndexerID: vodIndexerName, Indexer: vodIndexerName, Status: core.IndexerStatusAnswered,
		Results: len(releases), MS: duration.Milliseconds(), SourcePartial: partial,
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		status.Status = core.IndexerStatusTimedOut
	case err != nil:
		status.Status, status.Error = core.IndexerStatusError, "Provider unavailable. Try again."
	}
	return status
}

func (v *VODIndexer) controlledInner(ctx context.Context, req core.SearchRequest, opts core.IndexerSearchOptions) (core.IndexerSearchResult, error) {
	if inner, ok := v.Inner.(core.ControlledSearchIndexer); ok {
		return inner.SearchWithOptions(ctx, req, opts)
	}
	name := v.Name()
	if !req.AttachedOnly && !includesIndexer(ctx, opts, name, name) {
		return core.IndexerSearchResult{}, nil
	}
	started := time.Now()
	releases, err := v.Inner.Search(ctx, req)
	if err != nil {
		return core.IndexerSearchResult{}, err
	}
	return core.IndexerSearchResult{
		Releases: releases,
		Indexers: []core.IndexerSearchStatus{{
			IndexerID: name, Indexer: name, Status: core.IndexerStatusAnswered,
			Results: len(releases), MS: time.Since(started).Milliseconds(),
		}},
	}, nil
}

type controlledVODSearch struct {
	mu         sync.Mutex
	inner, vod vodSearchAnswer
	innerDone  bool
	vodDone    bool
	innerPoll  func(context.Context) core.IndexerSearchResult
}

func (v *VODIndexer) SearchWithOptions(ctx context.Context, req core.SearchRequest, opts core.IndexerSearchOptions) (core.IndexerSearchResult, error) {
	s := v.vodForSearch(ctx, req, opts)
	if s == nil || !v.hasVOD() {
		return v.controlledInner(ctx, req, opts)
	}

	started := time.Now()
	publish := opts.ContinueSearch
	bounded := opts.FirstResults || opts.MinResults > 0 || opts.WaitTimeout > 0
	detach := publish != nil && (bounded || opts.ContinuationContext != nil)
	parent := ctx
	if detach {
		parent = context.WithoutCancel(ctx)
	}

	limit := opts.BackgroundTimeout
	if limit <= 0 && (bounded || detach) {
		limit = 30 * time.Second
	}
	var runCtx context.Context
	var cancel context.CancelFunc
	if limit > 0 {
		runCtx, cancel = context.WithTimeout(parent, limit)
	} else {
		runCtx, cancel = context.WithCancel(parent)
	}
	stopService := context.AfterFunc(s.serviceContext(), cancel)
	stopContinuation := func() bool { return false }
	if opts.ContinuationContext != nil {
		stopContinuation = context.AfterFunc(opts.ContinuationContext, cancel)
	}
	state := &controlledVODSearch{}
	notify := make(chan struct{}, 1)
	signal := func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}
	if publish != nil {
		opts.ContinueSearch = func(poll func(context.Context) core.IndexerSearchResult) {
			state.mu.Lock()
			state.innerPoll = poll
			state.mu.Unlock()
		}
	}

	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		result, err := v.controlledInner(runCtx, req, opts)
		state.mu.Lock()
		state.inner, state.innerDone = vodSearchAnswer{result, err}, true
		state.mu.Unlock()
		signal()
	}()
	go func() {
		defer workers.Done()
		vodCtx, coverage := core.WithSearchCoverage(runCtx)
		releases, err := s.searchVOD(vodCtx, req, func(batch []core.Release) {
			state.mu.Lock()
			state.vod.result.Releases = append(state.vod.result.Releases, batch...)
			state.mu.Unlock()
			signal()
		})
		status := vodSearchStatus(releases, err, time.Since(started), coverage.Incomplete())
		state.mu.Lock()
		state.vod = vodSearchAnswer{core.IndexerSearchResult{Releases: releases, Indexers: []core.IndexerSearchStatus{status}}, err}
		state.vodDone = true
		state.mu.Unlock()
		signal()
	}()

	cleanup := func() {
		cancel()
		stopService()
		stopContinuation()
	}
	keepRunning := false
	defer func() {
		if keepRunning {
			go func() {
				workers.Wait()
				cleanup()
			}()
		} else {
			cleanup()
		}
	}()

	innerStatuses := v.pendingInnerStatuses(ctx, opts)
	snapshot := func(pollCtx context.Context, continuing, timedOut bool) (vodSearchAnswer, bool, bool) {
		state.mu.Lock()
		inner, vod := state.inner, state.vod
		innerDone, vodDone := state.innerDone, state.vodDone
		poll := state.innerPoll
		state.mu.Unlock()
		if innerDone && continuing && poll != nil {
			inner.result = poll(pollCtx)
		}
		if !innerDone {
			inner.result = vodUnfinished(innerStatuses, timedOut)
		}
		if !vodDone {
			partial := vod.result.Releases
			vod.result = vodUnfinished([]core.IndexerSearchStatus{{
				IndexerID: vodIndexerName, Indexer: vodIndexerName, Results: len(partial),
			}}, timedOut)
			vod.result.Releases = partial
		}
		return v.mergeVOD(pollCtx, inner, vod, true), innerDone, vodDone
	}

	var wait, settle <-chan time.Time
	if opts.WaitTimeout > 0 {
		timer := time.NewTimer(max(0, opts.WaitTimeout-time.Since(started)))
		defer timer.Stop()
		wait = timer.C
	}
	settleFor := opts.Settle
	if !opts.SettleSet && opts.FirstResults {
		settleFor = 250 * time.Millisecond
	}

waitLoop:
	for {
		answer, innerDone, vodDone := snapshot(ctx, false, false)
		if innerDone && vodDone {
			break
		}
		// The inner fan-out already applied its own early return policy.
		if innerDone && len(answer.result.Pending) > 1 {
			break
		}
		enough := opts.MinResults > 0 && countVODSearchResults(answer.result.Releases) >= opts.MinResults
		if enough && (opts.FirstResults || !opts.SettleSet) {
			break
		}
		if enough || (opts.FirstResults && len(answer.result.Releases) > 0) {
			if settleFor <= 0 {
				break
			}
			if settle == nil {
				timer := time.NewTimer(settleFor)
				defer timer.Stop()
				settle = timer.C
			}
		}
		select {
		case <-notify:
		case <-settle:
			break waitLoop
		case <-wait:
			break waitLoop
		case <-ctx.Done():
			break waitLoop
		case <-runCtx.Done():
			break waitLoop
		}
	}
	canContinue := publish != nil && runCtx.Err() == nil &&
		(ctx.Err() == nil || opts.ContinuationContext != nil)
	answer, innerDone, vodDone := snapshot(ctx, false, !canContinue)
	if canContinue && (len(answer.result.Pending) > 0 || !innerDone || !vodDone) {
		keepRunning = !innerDone || !vodDone
		publish(func(pollCtx context.Context) core.IndexerSearchResult {
			current, _, _ := snapshot(pollCtx, true, runCtx.Err() != nil)
			return current.result
		})
	}
	if !innerDone || !vodDone {
		core.NoteSearchIncomplete(ctx)
		if ctx.Err() != nil && len(answer.result.Releases) == 0 {
			return answer.result, ctx.Err()
		}
		// An unfinished source may still answer after an early snapshot.
		answer.err = nil
	}
	if ctx.Err() != nil && len(answer.result.Releases) == 0 {
		return answer.result, ctx.Err()
	}
	return answer.result, answer.err
}

func countVODSearchResults(releases []core.Release) int {
	seen := make(map[string]struct{}, len(releases))
	for _, r := range releases {
		key := r.ID
		if key == "" {
			key = r.GUID
		}
		if key == "" {
			key = r.Protocol + "|" + r.Name + "|" + r.StreamURL
		}
		seen[key] = struct{}{}
	}
	return len(seen)
}

func (v *VODIndexer) pendingInnerStatuses(ctx context.Context, opts core.IndexerSearchOptions) []core.IndexerSearchStatus {
	var statuses []core.IndexerSearchStatus
	if directory, ok := v.Inner.(core.IndexerDirectory); ok {
		for _, status := range directory.EnabledIndexerStatuses(core.IndexerStatusPending) {
			if includesIndexer(ctx, opts, status.IndexerID, status.Indexer) {
				statuses = append(statuses, status)
			}
		}
	} else if name := v.Name(); includesIndexer(ctx, opts, name, name) {
		statuses = append(statuses, core.IndexerSearchStatus{IndexerID: name, Indexer: name})
	}
	return statuses
}

func vodUnfinished(statuses []core.IndexerSearchStatus, timedOut bool) core.IndexerSearchResult {
	var result core.IndexerSearchResult
	for _, status := range statuses {
		if timedOut {
			status.Status = core.IndexerStatusTimedOut
		} else {
			status.Status = core.IndexerStatusPending
			result.Pending = append(result.Pending, core.IndexerRef{IndexerID: status.IndexerID, Indexer: status.Indexer})
		}
		result.Indexers = append(result.Indexers, status)
	}
	return result
}

func (v *VODIndexer) EnabledIndexerStatuses(status string) []core.IndexerSearchStatus {
	var out []core.IndexerSearchStatus
	if dir, ok := v.Inner.(core.IndexerDirectory); ok {
		out = dir.EnabledIndexerStatuses(status)
	}
	if v.hasVOD() {
		out = append(append([]core.IndexerSearchStatus(nil), out...), core.IndexerSearchStatus{
			IndexerID: vodIndexerName, Indexer: vodIndexerName, Status: status,
		})
	}
	return out
}

func (v *VODIndexer) EnabledIndexers() []core.IndexerSearchStatus {
	var out []core.IndexerSearchStatus
	if dir, ok := v.Inner.(core.IndexerDirectory); ok {
		out = dir.EnabledIndexers()
	}
	if v.hasVOD() {
		out = append(append([]core.IndexerSearchStatus(nil), out...), core.IndexerSearchStatus{IndexerID: vodIndexerName, Indexer: vodIndexerName})
	}
	return out
}
