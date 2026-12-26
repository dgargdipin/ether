package resolver

import (
	"bytes"
	"cmp"
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Staged health (config.Usenet.StagedHealth, off by default): a pre-play
// Usenet check answers after its first stage and checks the rest of the same
// sample in the background (core.StagedHealth). Every article an unstaged
// check verifies is still verified; only the point Play may start moves.
// A background stage that finds a missing article records exactly what a
// failed check records (verdict cache, failed-health and failed-grab marks,
// release-health report), and playback, which waits for the background
// verdict for this check (core.StagedHealth), fails over.

// Quick re-checks: a release whose 6 h trust expired after a passed check
// gets a smaller first stage when that pass is recent enough. Older posts
// that passed are steadier (takedowns come early in a post's life), so they
// keep the quick re-check for longer. The background stage always checks the
// whole remaining sample.
const (
	quickRecheckWindow       = 24 * time.Hour
	quickRecheckSettledAge   = 7 * 24 * time.Hour
	quickRecheckSettledWin   = 3 * 24 * time.Hour
	quickRecheckVeteranAge   = 30 * 24 * time.Hour
	quickRecheckVeteranWin   = 7 * 24 * time.Hour
	stagedHealthBookkeeping  = 30 * time.Second
	maxQuickRecheckRetention = quickRecheckVeteranWin
)

func (s *Service) stagedHealthOn() bool {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.stagedHealth
}

type androidOpeningHealthKey struct{}

func withAndroidOpeningHealth(ctx context.Context, req core.ResolveRequest) context.Context {
	if core.StagedHealthAllowed(ctx) && core.ExplicitPlay(ctx) && !req.PreferredOnly &&
		core.IsAutoVersionSelector(req.Prefer) && transcode.AndroidMatroskaHLS(req.Client) {
		return context.WithValue(ctx, androidOpeningHealthKey{}, true)
	}
	return ctx
}

// An Android Auto Play can open the file after the initial sample and keep
// checking the same NZB during opening. The playback gate honors the owner
// setting and the actual delivery path when deciding when playback can start.
func (s *Service) stagedHealthFor(ctx context.Context, rel core.Release, pinned bool) bool {
	return !pinned && !core.IsBackgroundCheck(ctx) && protocolOf(rel) == core.ProtocolUsenet && playbackSearch(ctx) &&
		core.StagedHealthAllowed(ctx) && (s.stagedHealthOn() ||
		ctx.Value(androidOpeningHealthKey{}) != nil && vault.KeyOf(rel) == "" && !rel.OpensOnDemand())
}

// quickRecheckWindowFor is how long after a passed check a re-check of rel
// may stage a quick first stage, by the post's age.
func quickRecheckWindowFor(rel core.Release, now time.Time) time.Duration {
	posted := cmp.Or(rel.UsenetDate, rel.PubDate)
	if posted.IsZero() || posted.After(now) {
		return quickRecheckWindow
	}
	switch age := now.Sub(posted); {
	case age >= quickRecheckVeteranAge:
		return quickRecheckVeteranWin
	case age >= quickRecheckSettledAge:
		return quickRecheckSettledWin
	}
	return quickRecheckWindow
}

// verifiedRetention is how long passed checks are kept: the trust window,
// or long enough to find the last pass of a quick re-check when staged
// health is on.
func (s *Service) verifiedRetention() time.Duration {
	if s.healthTTL > 0 && s.stagedHealthOn() {
		return max(s.healthTTL, maxQuickRecheckRetention)
	}
	return s.healthTTL
}

// quickRecheck uses a longer history window than playback trust.
func (s *Service) quickRecheck(ctx context.Context, rel core.Release, keys []string) bool {
	now := s.now()
	return len(s.verifiedAmongAt(ctx, keys, now, quickRecheckWindowFor(rel, now))) > 0
}

// stagedCheck is what the background verdict of one staged check needs to
// record a damaged release.
type stagedCheck struct {
	s          *Service
	ctx        context.Context // values of the check, without its deadline
	rel        core.Release
	nzb        []byte
	verifyKeys []string
	snapshot   map[string]*verificationGeneration
	extraKeys  []string
	healthKeys []string
	evidence   *core.ReleaseEvidence // the first stage's provider facts
	request    *core.StagedHealth

	mu         sync.Mutex
	completed  bool
	passed     *core.ReleaseEvidence
	openedOnce bool
	open       *stagedOpen
}

type stagedOpen struct {
	ctx      context.Context
	evidence *core.ReleaseEvidence
}

// newStagedCheck prepares a staged check of rel. The returned request goes
// on the check's context (core.WithStagedHealth).
func (s *Service) newStagedCheck(ctx context.Context, rel core.Release, nzb []byte, verifyKeys, extraKeys, healthKeys []string, evidence *core.ReleaseEvidence) *stagedCheck {
	c := &stagedCheck{
		s: s, ctx: context.WithoutCancel(ctx), rel: rel, nzb: nzb,
		verifyKeys: verifyKeys, extraKeys: extraKeys, healthKeys: healthKeys, evidence: evidence,
	}
	c.request = &core.StagedHealth{
		Quick:                 s.quickRecheck(ctx, rel, verifyKeys),
		RequireBeforePlayback: !s.stagedHealthOn(),
		Done:                  c.done, Opened: c.opened,
	}
	c.verifyKeys = appendUniqueKey(append([]string(nil), verifyKeys...), exactPlaybackHealthKey(rel.ID, nzb))
	c.snapshot = s.captureVerification(c.verifyKeys)
	return c
}

// started reports whether the check answered after its first stage, so
// the passed check's release-health report waits for the background stage.
func (c *stagedCheck) started() bool { return c != nil && c.request.Started() }

func (c *stagedCheck) done(r core.StagedHealthResult) {
	s := c.s
	// A failed check made during Play's speculative candidate checks is
	// recorded once its result is used; a background verdict has no later
	// caller, so it is recorded here, outside the speculative marker.
	ctx := context.WithValue(c.ctx, speculativeHealthKey{}, nil)
	ctx, cancel := context.WithTimeout(ctx, stagedHealthBookkeeping)
	defer cancel()
	stop := context.AfterFunc(s.bgCtx, cancel)
	defer stop()
	switch {
	case r.Err == nil:
		s.markVerifiedSnapshot(ctx, c.verifyKeys, c.snapshot)
		s.recordUsenetVerdict(c.rel, c.nzb, true, "")
	case r.Damaged():
		s.unverify(ctx, c.verifyKeys)
		s.recordUsenetVerdict(c.rel, c.nzb, false, r.Err.Error())
		s.recordFailedValidation(ctx, c.rel, validation{rel: c.rel, healthChecked: true, err: r.Err, extraContentKeys: c.extraKeys})
		if c.evidence != nil && s.releaseHealth != nil {
			s.releaseHealth.ObserveStaged(ctx, c.rel, c.healthKeys, c.nzb, r.Evidence, r.Err, false, false, true)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.completed = true
	if r.Err == nil && c.evidence != nil && s.releaseHealth != nil {
		_, c.passed = core.WithReleaseEvidence(ctx)
		for _, evidence := range []*core.ReleaseEvidence{c.evidence, r.Evidence} {
			if evidence != nil {
				hosts, _ := evidence.Hosts()
				for _, host := range hosts {
					c.passed.NoteHost(host)
				}
			}
		}
		s.releaseHealth.ObserveStaged(ctx, c.rel, c.healthKeys, c.nzb, c.passed, nil, true, false, true)
	}
	c.settleOpen()
	c.ctx, c.snapshot, c.evidence = nil, nil, nil
	c.verifyKeys, c.extraKeys = nil, nil
}

// opened records the first successful open of this attempt. The opener and
// completion callback can arrive in either order.
func (c *stagedCheck) opened(ctx context.Context, rel core.Release, data []byte, evidence *core.ReleaseEvidence) bool {
	if c.rel.ID != rel.ID || !bytes.Equal(c.nzb, data) {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.openedOnce {
		c.openedOnce = true
		c.open = &stagedOpen{ctx: context.WithoutCancel(ctx), evidence: evidence}
		c.settleOpen()
	}
	return true
}

// settleOpen runs under mu. Fresh open evidence can be reported on its own.
// A cached open inherits the completed check's hosts for its event only.
func (c *stagedCheck) settleOpen() {
	if !c.completed || c.open == nil {
		return
	}
	o := c.open
	c.open = nil
	if c.passed == nil {
		return
	}
	evidence := o.evidence
	var fresh bool
	if evidence != nil {
		hosts, _ := evidence.Hosts()
		fresh = len(hosts) > 0
	}
	if !fresh {
		evidence = c.passed
	}
	c.s.releaseHealth.ObserveStaged(o.ctx, c.rel, c.healthKeys, c.nzb, evidence, nil, true, true, fresh)
}

// unverify drops stale pass records. The failed validation is recorded
// separately using the same release and content keys.
func (s *Service) unverify(ctx context.Context, keys []string) {
	var scopes []string
	for _, key := range keys {
		scopes = appendUniqueKey(scopes, verificationScope(key))
	}
	for _, scope := range scopes {
		if err := s.revokeVerification(ctx, scope); err != nil {
			s.log.Warn("could not revoke release health", "error", err)
		}
	}
}
