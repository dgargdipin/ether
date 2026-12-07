package resolver

import (
	"context"
	"errors"
	"maps"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/sockerr"
)

// unverifiedReason marks a winner committed to after every health check
// timed out: nothing contradicted it, but nothing confirmed it either.
const unverifiedReason = "played unverified after health checks timed out"

// minForegroundHealthCheck is the minimum Usenet health-check window granted
// to a candidate on an interactive play even when indexer discovery already
// consumed playStartDeadline.
const minForegroundHealthCheck = 1500 * time.Millisecond

// unverifiedPool collects, for one Resolve call, the candidates whose NZB
// was fetched but whose health check timed out. A congested provider can
// time out every check while it is still serving articles; when nothing
// verifies, the best-ranked of these is played rather than nothing, and
// mid-stream failover covers the rest. An unreachable provider is not
// congestion: those checks never qualify, so an outage still fails fast.
type unverifiedPool struct {
	mu           sync.Mutex
	nzbs         map[string][]byte // release id -> fetched NZB
	previous     map[string][]byte // prior capped passes, read-only
	final        bool
	warm         recentWarmPick // consumed by this Resolve only
	playDeadline time.Time      // zero for speculative/background resolves
}

type unverifiedPoolKey struct{}

func withUnverifiedPool(ctx context.Context) (context.Context, *unverifiedPool) {
	previous, final := core.ValidationPass(ctx)
	p := &unverifiedPool{nzbs: map[string][]byte{}, final: final}
	if previous != nil {
		p.previous = previous.NZBs
	}
	if !core.IsSpeculative(ctx) && !core.IsBackgroundCheck(ctx) {
		p.playDeadline = time.Now().Add(playStartDeadline)
		ctx = core.WithDebridPlaybackDeadline(ctx, p.playDeadline)
	}
	return context.WithValue(ctx, unverifiedPoolKey{}, p), p
}

// continuation snapshots the timeout evidence after the pass's checks have
// been joined. A later decisive check supersedes a timeout from an earlier pass.
func (p *unverifiedPool) continuation(err error, tr *Trace) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.previous)+len(p.nzbs) == 0 {
		return err
	}
	nzbs := make(map[string][]byte, len(p.previous)+len(p.nzbs))
	maps.Copy(nzbs, p.previous)
	for _, c := range tr.Candidates {
		if supersedesTimeout(c) {
			delete(nzbs, c.ReleaseID)
		}
	}
	maps.Copy(nzbs, p.nzbs)
	if len(nzbs) == 0 {
		return err
	}
	return &core.ValidationContinuation{Cause: err, NZBs: nzbs}
}

func supersedesTimeout(c CandidateTrace) bool {
	return c.Attempted && c.Rejected && !errors.Is(c.err, errHealthBudget) && !(c.HealthChecked && checkTimedOut(c.err))
}

// withForegroundHealthDeadline caps an interactive Usenet health check to
// the play-start target (with a minForegroundHealthCheck floor so a healthy
// candidate still gets a fair chance to verify after slow discovery).
// Never extends an earlier parent deadline.
func withForegroundHealthDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	p, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
	if p == nil || p.playDeadline.IsZero() {
		return ctx, func() {}
	}
	cutoff := p.playDeadline
	if floor := time.Now().Add(minForegroundHealthCheck); cutoff.Before(floor) {
		cutoff = floor
	}
	if parent, ok := ctx.Deadline(); ok && !parent.After(cutoff) {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, cutoff)
}

func pastPlayDeadline(ctx context.Context) bool {
	p, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
	return p != nil && !p.playDeadline.IsZero() && !time.Now().Before(p.playDeadline)
}

func hasUnverified(ctx context.Context) bool {
	p, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
	if p == nil {
		return false
	}
	p.mu.Lock()
	n := len(p.nzbs)
	p.mu.Unlock()
	return n > 0
}

// pastPlayDeadlineWithUnverified reports that the interactive cold-start
// budget has elapsed and at least one fetched NZB timed out inconclusively,
// so launching further validation waves would push cold start toward the
// 25 s validationBudget instead of handing off to lastResort.
func pastPlayDeadlineWithUnverified(ctx context.Context) bool {
	return pastPlayDeadline(ctx) && hasUnverified(ctx)
}

// noteValidation keeps a timed-out candidate's NZB for the last resort.
// It is a no-op outside a Resolve call and for every other outcome.
func noteValidation(ctx context.Context, rel core.Release, v validation) {
	p, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
	if p == nil || !inconclusiveCheck(v) {
		return
	}
	p.mu.Lock()
	p.nzbs[rel.ID] = v.nzb
	p.mu.Unlock()
}

// drainValidations notes the results of checks still running when a
// validation pass ended early (its budget ran out). Call after joining the
// workers, so every result they will send is already buffered.
func drainValidations(ctx context.Context, cands []candidate, results <-chan validation) {
	for {
		select {
		case v := <-results:
			noteDroppedValidation(ctx, cands, v)
		default:
			return
		}
	}
}

func noteDroppedValidation(ctx context.Context, cands []candidate, v validation) {
	for _, fv := range v.fallbacks {
		noteValidation(ctx, fv.rel, fv.val)
	}
	if v.promoted == nil {
		rel := cands[v.index].rel
		if v.rel.ID != "" {
			rel = v.rel
		}
		noteValidation(ctx, rel, v)
	}
}

// inconclusiveCheck reports a check that fetched the NZB and then ran out
// of time (see checkTimedOut). Every other failure is either decisive
// (missing or corrupt articles, an archive or PAR2 rejection, a debrid
// miss, an unhealthy sample) or means no provider could be reached.
func inconclusiveCheck(v validation) bool {
	return len(v.nzb) > 0 && v.healthChecked && checkTimedOut(v.err)
}

// checkTimedOut reports a timeout-class check failure: the check's or the
// validation budget's deadline, or an i/o deadline such as a provider's
// idle-read (stall) timeout. Those happen while a provider is slow but
// answering. It is false for anything saying the providers cannot serve
// at all, even when it also carries a timeout: none usable, every one in
// breaker backoff or locked out (core.ErrSourceUnavailable), and failed
// dials, refused connections or DNS errors.
func checkTimedOut(err error) bool {
	if err == nil || permanentFailure(err) || errors.Is(err, core.ErrSourceUnavailable) || sockerr.IsConnRefused(err) {
		return false
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return false
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// lastResort commits to the best-ranked candidate whose checks were only
// inconclusive, when no candidate verified. ranked is every candidate this
// call considered, best first (a viewer's or owner's preferred release
// leads). The winner is not recorded as verified or as available; the
// other candidates without a confirmed failure stay as failover alternates.
// Background checks (availability validation) never take it: for them an
// unverified release is no answer.
func (s *Service) lastResort(ctx context.Context, p *unverifiedPool, key core.RatingKey, ranked []candidate, tr *Trace) *core.Resolution {
	if ctx.Err() != nil || core.IsBackgroundCheck(ctx) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	nzbFor := func(c candidate) []byte {
		if nzb := p.nzbs[c.rel.ID]; len(nzb) > 0 {
			return nzb
		}
		ct := tr.Candidates[c.trace]
		if !ct.Rejected || (ct.HealthChecked && checkTimedOut(ct.err)) {
			if p.final && len(p.previous[c.rel.ID]) > 0 {
				return p.previous[c.rel.ID]
			}
			if p.warm.matches(c.rel) && s.now().Before(p.warm.expires) &&
				!s.recentlyFailedRelease(p.warm.release) && !s.isBadRelease(p.warm.release) {
				return p.warm.nzb
			}
		}
		return nil
	}
	var expanded []candidate
	for _, c := range ranked {
		base := c
		base.fallbacks = nil
		expanded = append(expanded, base)
		for _, fb := range c.fallbacks {
			if len(nzbFor(fb)) > 0 {
				fbCopy := fb
				fbCopy.fallbacks = nil
				expanded = append(expanded, fbCopy)
			}
		}
	}
	for _, c := range expanded {
		nzb := nzbFor(c)
		// Another Resolve may have confirmed this release dead meanwhile.
		if len(nzb) == 0 || s.recentlyFailedRelease(c.rel) || s.isBadRelease(c.rel) {
			continue
		}
		if s.checkReleaseChoice(ctx, c.rel, nzb) != nil {
			continue
		}
		var keep []candidate
		for _, o := range expanded {
			if !slices.ContainsFunc(keep, func(k candidate) bool { return k.rel.ID == o.rel.ID }) {
				keep = append(keep, o)
			}
		}
		winner := slices.IndexFunc(keep, func(k candidate) bool { return k.rel.ID == c.rel.ID })
		ct := &tr.Candidates[c.trace]
		ct.Reason = unverifiedReason + ": " + ct.Reason
		tr.Winner = c.rel.ID
		tr.Unverified = true
		tr.Err = ""
		s.log.Info("resolver: playing unverified release after health checks timed out", "title", key, "release_ref", logredact.Fingerprint(c.rel.ID))
		// Inconclusive candidates stay usable alternates; confirmed
		// failures and fetches that produced no NZB do not.
		res := s.resolutionSkipping(key, keep, winner, nzb, tr.preferredRelease == c.rel.ID, func(o candidate) bool {
			return tr.Candidates[o.trace].Rejected && len(nzbFor(o)) == 0
		})
		res.ValidationFallback = p.final
		if c.fallback || c.belowScore {
			res.QualityFallback = qualityFallbackReason(c.rel, tr)
			tr.Downgrade = res.QualityFallback
		}
		return res
	}
	return nil
}

// concat joins candidate lists into a new slice, preserving their order.
func concat(lists ...[]candidate) []candidate {
	var out []candidate
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}
