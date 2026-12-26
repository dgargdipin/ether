package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// resolveCallCapKey carries a duration that caps the plugin call a new flight
// makes, in place of the usual flight budget. The cap is the deadline the
// guest sees.
type resolveCallCapKey struct{}

// hostRefusedKey carries the ids in the exclude list that the host itself
// refused earlier (ErrPluginAnswer), as opposed to ones a user failed over.
// callPluginResolve sends them as client.host_refused.
type hostRefusedKey struct{}

func withHostRefused(ctx context.Context, ids []string) context.Context {
	if len(ids) == 0 {
		return ctx
	}
	return context.WithValue(ctx, hostRefusedKey{}, ids)
}

func (r *KindResolver) resolveSourcesFlight(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, item core.KindItem, partIdx *int, source string, accept, exclude []string) (kindResolveResult, error) {
	if item.Unavailable != nil {
		return kindResolveResult{}, core.ErrNotAvailable
	}
	if r.mgr == nil {
		return kindResolveResult{}, core.ErrSourceUnavailable
	}
	if err := ctx.Err(); err != nil {
		return kindResolveResult{}, err
	}
	fk := flightKeyForItemSource(item.Ref, partIdx, source)
	key := fk
	key.background = core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx)
	play := !key.background && r.preparingWait > 0 &&
		(ctx.Value(preparingWaitKey{}) != nil || core.IndexerPurpose(ctx) == core.IndexerPurposePlayback)
	// A real play must not join a single-slice detail or speculative call.
	// The re-ask's capped call and a host_refused hint make a different call
	// from a plain one with the same exclude, so they key separately: a normal
	// press must not join a flight capped to a few seconds.
	hostRefused, _ := ctx.Value(hostRefusedKey{}).([]string)
	callCap, _ := ctx.Value(resolveCallCapKey{}).(time.Duration)
	priorityProbe := ctx.Value(kindPriorityProbeKey{}) != nil
	_, refreshWinner := ctx.Value(kindPriorityProbeKey{}).(kindSavedVideoRefresh)
	trackPlay := play && callCap == 0 && isKindTrack(rec, lib, item)
	if play || len(accept) > 0 || len(exclude) > 0 || len(hostRefused) > 0 || callCap > 0 || priorityProbe {
		variant, _ := json.Marshal(struct {
			Priority    bool `json:",omitempty"`
			Refresh     bool `json:",omitempty"`
			Play        bool
			Accept      []string
			Exclude     []string
			HostRefused []string      `json:",omitempty"`
			Cap         time.Duration `json:",omitempty"`
		}{priorityProbe, refreshWinner, play, accept, exclude, hostRefused, callCap})
		key.variant = string(variant)
	}

	r.flightMu.Lock()
	if r.flightClosed {
		r.flightMu.Unlock()
		return kindResolveResult{}, context.Canceled
	}
	now := time.Now()
	for k, f := range r.flights {
		if !f.expires.IsZero() && !now.Before(f.expires) {
			delete(r.flights, k)
		}
	}
	fl := r.flights[key]
	if fl == nil {
		if len(r.flights) >= maxKindCandidateCacheEntries {
			r.flightMu.Unlock()
			return kindResolveResult{}, core.ErrJobsBusy
		}
		if partIdx != nil {
			part := *partIdx
			partIdx = &part
		}
		accept, exclude = slices.Clone(accept), slices.Clone(exclude)
		budget := plugins.ResolverTotal + 5*time.Second
		if play {
			budget = kindResolveFlightBudget
		}
		deadline := now.Add(budget)
		if callCap > 0 || priorityProbe {
			if capped, ok := ctx.Deadline(); ok {
				deadline = capped
			}
		}
		rctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
		var queryLog *core.SearchLog
		if !priorityProbe && r.recordsKindTrace(ctx) {
			rctx, queryLog = core.WithSearchLog(rctx)
		}
		rctx, state := withResolveSearchState(rctx)
		if play {
			state.playbackCtx = rctx
		}
		fl = &resolveFlight{done: make(chan struct{}), cancel: cancel, search: state}
		r.flights[key] = fl
		r.flightWG.Add(1)
		go func() {
			defer r.flightWG.Done()
			defer func() {
				if p := recover(); p != nil {
					fl.err = fmt.Errorf("kindresolver: resolve panic: %v", p)
				}
				cancel()
				r.flightMu.Lock()
				if r.flights[key] == fl {
					if fl.keep {
						fl.expires = time.Now().Add(kindResolveRetryTTL)
					} else {
						delete(r.flights, key)
					}
				}
				close(fl.done)
				r.flightMu.Unlock()
			}()
			if queryLog != nil {
				defer func() { r.recordKindSearch(rctx, rec.PluginID, item, queryLog, time.Since(now)) }()
			}
			for {
				fl.result, fl.err = r.callPluginResolve(rctx, rec, lib, item, partIdx, source, accept, exclude)
				var decision *kindDecisionError
				if callCap > 0 || !play || !errors.Is(fl.err, core.ErrPreparing) || errors.Is(fl.err, core.ErrDownloadQueued) ||
					errors.As(fl.err, &decision) {
					break
				}
				timer := time.NewTimer(min(preparingPollDelay(fl.err), time.Until(deadline)))
				select {
				case <-rctx.Done():
					timer.Stop()
				case <-timer.C:
				}
				if rctx.Err() != nil {
					fl.err = state.resolveFlightEndError(rctx.Err(), trackPlay)
					return
				}
			}
			if rctx.Err() != nil {
				fl.err = state.resolveFlightEndError(rctx.Err(), trackPlay)
				return
			}
			// A mixed reply includes a request-bound fallback. Resolve again on
			// the next play so a completed job can supply its prepared source.
			if (!priorityProbe || refreshWinner) && callCap == 0 && len(hostRefused) == 0 && fl.result.pendingFallback == nil && (source == "" || play) && fl.err == nil && len(fl.result.sources) > 0 && rctx.Err() == nil && !state.answeredPartial() {
				if source == "" && len(exclude) == 0 && r.items != nil {
					err := r.items.SavePartCandidates(rctx, item.Ref, partIdx, fl.result.sources,
						func(saved, cand core.PlayableSource) bool {
							return playableSourceRelease(saved, item.Title).ID == playableSourceRelease(cand, item.Title).ID
						}, candidateParts(item, partIdx, fl.result.sources)...)
					if err == nil {
						r.storeCandidates(fk, fl.result.sources)
					}
				} else if source != "" {
					r.storeBoundCandidates(rctx, item, partIdx, fk, fl.result.sources)
				} else if r.items != nil {
					if err := r.items.PublishCandidateParts(rctx, candidateParts(item, partIdx, fl.result.sources)); err == nil {
						changed, _ := r.items.AppendPartCandidates(rctx, item.Ref, partIdx, fl.result.sources, func(src core.PlayableSource) string {
							return playableSourceRelease(src, item.Title).ID
						})
						if changed {
							r.deleteCandidates(fk)
						}
					}
				}
			}
		}()
	}
	r.flightMu.Unlock()

	var wait <-chan time.Time
	if !priorityProbe && play && callCap == 0 && !plugins.FrontendPreparationHold(ctx) {
		budget := r.preparingWait
		if trackPlay {
			budget = min(max(budget, kindTrackPreparingWait), kindResolveFlightBudget)
		}
		if deadline, ok := ctx.Deadline(); ok {
			budget = min(budget, time.Until(deadline)-kindPreparingDeadlineMargin)
		}
		timer := time.NewTimer(budget)
		defer timer.Stop()
		wait = timer.C
	}

	select {
	case <-fl.done:
		return r.takeResolveResult(key, fl)
	case <-wait:
		if r.keepResolveForRetry(key, fl) {
			if fl.search.hasPending() {
				return kindResolveResult{}, core.PreparingFromPending(250)
			}
			return kindResolveResult{}, fl.search.searchError(core.ErrPrepareSlow, "timed out")
		}
		return r.takeResolveResult(key, fl)
	case <-ctx.Done():
		if !priorityProbe && play && callCap == 0 {
			r.keepResolveForRetry(key, fl)
		}
		return kindResolveResult{}, fl.search.resolveEndError(ctx.Err())
	}
}

// keepResolveForRetry retains the result if the request leaves before the
// flight finishes. The next waiter consumes it, including a terminal error.
func (r *KindResolver) keepResolveForRetry(key resolveFlightKey, fl *resolveFlight) bool {
	r.flightMu.Lock()
	defer r.flightMu.Unlock()
	select {
	case <-fl.done:
		return false
	default:
		if r.flights[key] == fl {
			fl.keep = true
		}
		return true
	}
}

func (r *KindResolver) takeResolveResult(key resolveFlightKey, fl *resolveFlight) (kindResolveResult, error) {
	r.flightMu.Lock()
	if r.flights[key] == fl {
		delete(r.flights, key)
	}
	r.flightMu.Unlock()
	return fl.result, fl.err
}

func (s *resolveSearchState) resolveEndError(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	return s.searchError(core.PreparingFromPending(2000), "timed out")
}

func (s *resolveSearchState) resolveFlightEndError(err error, trackPlay bool) error {
	// This flight used its budget and its indexers finished with incomplete
	// results. Retrying would immediately repeat that failed search.
	if trackPlay && errors.Is(err, context.DeadlineExceeded) && s.settledIncompleteSearch() {
		return s.searchError(core.ErrSourceUnavailable, "timed out")
	}
	return s.resolveEndError(err)
}

func (s *resolveSearchState) settledIncompleteSearch() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlight > 0 || len(s.searches) == 0 || (s.budgetSkipped && s.indexerAnswered) {
		return false
	}
	for _, outcome := range s.searches {
		if outcome.pending || outcome.hostBusy {
			return false
		}
	}
	return true
}
