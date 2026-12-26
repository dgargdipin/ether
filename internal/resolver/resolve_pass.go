package resolver

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/debuggate"
)

// resolvePass is one attempt to turn a title into a playable release. Each
// stage in resolvePassStages reads and writes this state; finish settles it.
// Only the goroutine running the pass touches it. A pass is used once.
type resolvePass struct {
	s *Service

	// The request. ctx carries the pass's budgets and policy to every call.
	ctx                 context.Context // narrowed by stages as they learn more
	callerCtx           context.Context // without this pass's own deadline
	cancelDeadline      context.CancelFunc
	req                 core.ResolveRequest // stages may rewrite Prefer, PreferredOnly and Exclude
	requestedPreference string              // req.Prefer before any stage rewrote it
	preferredOnly       bool                // req.PreferredOnly before any stage rewrote it
	title               *core.Title
	profile             core.QualityProfile
	profileIdentity     string
	quality             config.Quality
	decision            profileDecision
	route               *usenetRouting // nil when all sources compete in one pass

	// The result. A stage answers with it; finish may amend it.
	resolved   *core.Resolution
	resolveErr error

	// What the result will say about itself.
	trace                  Trace
	started                time.Time
	queryLog               *core.SearchLog
	coverage               *core.SearchCoverage // whether every indexer answered
	selector               string               // the version selector the request came with
	slotRelease            string               // the release that fulfils selector
	slotAutoFulfilled      bool                 // any result fulfils selector
	choiceReason           string               // why a saved choice decided
	rememberedVersion      bool
	optimisticPick         bool // chosen before its health check finished
	hasOverride            bool // owner configured source override applies
	allowScreenEncodeLimit bool
	failedReleases         []string
	failedPreference       string // the preferred pin that did not play
	pinFailure             *core.PinnedReleaseError

	// What finish has to do. Set by the stage that makes it necessary.
	fingerprint       string // profile fingerprint for the vault
	choiceFingerprint string // empty when the viewer picked the release
	autoPickKey       autoSelectionKey
	savesChoice       bool
	remembersAuto     bool
	tracing           bool
	reportsSearch     bool

	// Releases to skip, and the kind of request this is.
	exclusions         core.ReleaseExclusions
	hasExclude         bool
	hasFailoverExclude bool
	exclude            map[string]bool
	skipIDs            map[string]bool // exclude and the releases set aside as slow
	streamOnly         bool            // the More versions selector
	warming            bool            // a warm-up, not a viewer
	warmKey            warmPickKey
	shareWarmPick      bool
	preferLocal        bool
	localTried         bool // tryLocalFile ran before the cached copies
	hdrAuto            bool
	threeD             string
	requiredLanguage   string

	// Choices made before this request. nil when there is none that applies.
	pin          *Pin
	pinID        string
	titleChoice  *ViewerChoice              // the version the viewer saved for this title
	choiceFailed bool                       // tryTitleChoice checked titleChoice and it did not play
	showChoice   *ViewerChoice              // the version the viewer saved for the series
	seriesTried  bool                       // showChoice had its turn ahead of Auto's order
	besideSeries map[string]*candidateCheck // checks made before or beside a slow showChoice
	offer        core.Release               // the concrete release behind a menu entry
	pickedSlot   bool
	offerFailed  bool

	// Releases known without asking an indexer.
	localFiles         []core.Release
	waitForLocal       bool // a local file's check has not finished
	library            []core.Release
	retryLibrary       bool             // the kept release that fit did not play
	forgotten          bool             // this title's cached search was discarded
	prepared           *core.Resolution // verified by an earlier request
	preparedAlternates []core.Release
	profileChanged     bool // prepared was chosen under another profile
	playPick           recentWarmPick
	discovered         []core.Release // from feeds
	searchFeed         bool
	previousResults    []core.Release

	// The search and what it found.
	search           core.SearchRequest
	searchCtx        context.Context
	forceFresh       bool
	recheckingProbe  bool
	early            *searchPreparation // checks started while indexers answer
	results          []core.Release     // every release found so far
	searchErr        error
	cachedIncomplete bool
	reusedTitlePage  bool

	// The search shared between a Usenet-first pass and its fallback.
	handoff        *usenetSearchHandoff // the first pass's search
	newlyArrived   []core.Release
	searchedRows   []core.Release // for the fallback pass
	shareDiscovery bool

	// A search still running after the first results were ranked.
	tailEligible            bool
	tailCtx                 context.Context
	cancelTail              context.CancelFunc
	lateReplacementEligible bool
	lateReplacementTried    bool

	// The slate and its checks.
	config          config.Resolver
	candidates      []candidate // best first
	clientRejected  bool        // a release was ruled out for this client only
	inconclusive    *unverifiedPool
	playChecks      *autoPlayChecks
	checks          candidateChecks
	lead            []candidate // tried before the primary candidates
	preferTried     bool
	reference       int // the height below which a release is a downgrade
	primary         []candidate
	primaryUncached bool
	downgrades      []candidate

	// The rescue: one broader search when the slate has nothing to play.
	rescueHandled bool
	rescueSkipped bool
	rescueReady   <-chan rescueAnswer
	hedge         chan rescueAnswer
	cancelHedge   context.CancelFunc
	rescuePrimary []candidate
	rescueChecks  candidateChecks
	exhausted     bool // every search completed with nothing to play

	// Failures kept until every source has had its turn.
	primaryErr    error
	optimisticErr error
	budgetErr     error
	moreToCheck   bool // a later slate has files this pass may not check
	deferTimeout  bool // let lower tiers check before reporting a timeout
}

// passAnswer is what a stage reports: nothing yet, or the pass's result.
type passAnswer struct {
	done       bool
	resolution *core.Resolution
	err        error
}

// nextStage lets the pass continue.
var nextStage passAnswer

// answered ends the pass with its result.
func answered(resolution *core.Resolution, err error) passAnswer {
	return passAnswer{done: true, resolution: resolution, err: err}
}

// resolvePassStages runs in order until a stage answers. The last always does.
// A stage may rely on every earlier stage having run.
var resolvePassStages = [...]func(*resolvePass) passAnswer{
	(*resolvePass).openContext,
	(*resolvePass).startTrace,
	(*resolvePass).choosePin,
	(*resolvePass).tryPin,
	(*resolvePass).tryCachedCopy,
	(*resolvePass).tryLocalFile,
	(*resolvePass).tryTitleChoice,
	(*resolvePass).loadShowChoice,
	(*resolvePass).loadPrepared,
	(*resolvePass).tryLibrary,
	(*resolvePass).prepareSearch,
	(*resolvePass).tryReadySource,
	(*resolvePass).tryFeed,
	(*resolvePass).decideFreshness,
	(*resolvePass).searchIndexers,
	(*resolvePass).mergeResults,
	(*resolvePass).rankResults,
	(*resolvePass).followTail,
	(*resolvePass).trySavedChoices,
	(*resolvePass).resolveSlot,
	(*resolvePass).rescueEmptySlate,
	(*resolvePass).settleEmptySlate,
	(*resolvePass).orderCandidates,
	(*resolvePass).tryPreferred,
	(*resolvePass).prepareCandidates,
	(*resolvePass).tryOptimisticStart,
	(*resolvePass).hedgeRescue,
	(*resolvePass).checkPrimary,
	(*resolvePass).checkRescue,
	(*resolvePass).checkDowngrades,
	(*resolvePass).reportMore,
	(*resolvePass).settleFailure,
}

// resolvePass runs one pass over the sources route allows, or over all of them
// when route is nil.
func (s *Service) resolvePass(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, q config.Quality, dec profileDecision, route *usenetRouting) (*core.Resolution, error) {
	pass := &resolvePass{s: s, ctx: ctx, req: req, profile: profile, quality: q, decision: dec, route: route}
	pass.run()
	return pass.resolved, pass.resolveErr
}

func (pass *resolvePass) run() {
	defer pass.finish()
	for _, stage := range resolvePassStages {
		if answer := stage(pass); answer.done {
			pass.resolved, pass.resolveErr = answer.resolution, answer.err
			return
		}
	}
}

// finish settles the pass. Read it from the bottom up: each step runs after
// the ones below it, even if one of them panics, and may change the result
// the steps above it see. A step whose stage never ran does nothing.
func (pass *resolvePass) finish() {
	defer pass.releaseDeadline()
	defer pass.saveChoice()
	defer pass.labelResolution()
	defer pass.rememberAutoPick()
	defer pass.settleTrace()
	defer pass.reportMoreUsenet()
	defer pass.settleUnverified()
	defer pass.markVerifiedReuse()
	defer pass.cancelLosingChecks()
	defer pass.closeEarlySearch()
	defer pass.handOffSearch()
	defer pass.stopTailSearch()
	defer pass.reportSearchOutcome()
	defer pass.checks.close()
	defer pass.stopRescueHedge()
	defer pass.rescueChecks.close()
}

// releaseDeadline frees the quality comparison's deadline.
func (pass *resolvePass) releaseDeadline() {
	if pass.cancelDeadline == nil {
		return
	}
	pass.cancelDeadline()
}

// saveChoice records the release that played in the vault.
func (pass *resolvePass) saveChoice() {
	if !pass.savesChoice {
		return
	}
	s := pass.s
	if pass.resolved != nil && (pass.route == nil || !pass.route.compareQuality) {
		r := pass.resolved.Release
		var payload []byte
		if r.Protocol == core.ProtocolTorrent {
			payload = pass.resolved.NZB
		}
		// The write can wait in a queue. It holds these values, not the pass.
		title, fingerprint := pass.req.Title, pass.choiceFingerprint
		write := func(ctx context.Context) error {
			if err := s.recordChoice(ctx, r, fingerprint, payload); err != nil {
				return err
			}
			return s.recordLibraryTitle(ctx, title, r, payload)
		}
		if p, err := debrid.DecodePayload(payload); err == nil &&
			debrid.StagePlayVault(pass.callerCtx, p.InfoHash, "choice", func(ctx context.Context) { _ = write(ctx) }) {
			return
		}
		s.persistChoice(pass.callerCtx, write)
	}
}

// labelResolution states which version selector the result fulfils and which
// preferences failed on the way.
func (pass *resolvePass) labelResolution() {
	if pass.resolved == nil && pass.pinFailure != nil && errors.Is(pass.resolveErr, core.ErrNotAvailable) {
		pass.resolveErr = pass.pinFailure
	}
	if pass.resolved != nil {
		copy := *pass.resolved
		copy.VersionSelector = ""
		if (pass.slotRelease != "" && copy.Release.ID == pass.slotRelease) || (pass.slotAutoFulfilled && pass.selector != "") {
			copy.VersionSelector = pass.selector
		}
		if len(pass.failedReleases) > 0 {
			copy.FailedReleases = pass.failedReleases
		}
		copy.PreferenceFailed = pass.failedPreference
		pass.resolved = &copy
	}
}

// rememberAutoPick lets the version menu show what Auto chose.
func (pass *resolvePass) rememberAutoPick() {
	if !pass.remembersAuto {
		return
	}
	s := pass.s
	if pass.resolved != nil && pass.callerCtx.Err() == nil && (pass.route == nil || !pass.route.compareQuality) {
		s.rememberSlotAuto(pass.autoPickKey, pass.resolved, pass.trace.PinStatus == "used", pass.choiceReason != "")
	}
}

// settleTrace combines this pass with the one it follows, decides whether
// another pass is needed and, if not, publishes the decision trace.
func (pass *resolvePass) settleTrace() {
	if !pass.tracing {
		return
	}
	s := pass.s
	if pass.route != nil {
		if pass.route.only {
			pass.trace.Routing = "Always Usenet"
		} else {
			pass.trace.Routing = "Usenet first"
		}
		if pass.route.fallback {
			if held := pass.route.qualityFallback; held != nil {
				if pass.callerCtx.Err() != nil {
					if pass.resolved != nil {
						pass.resolved.StagedHealth.Cancel()
					}
					held.StagedHealth.Cancel()
					pass.resolved, pass.resolveErr = nil, pass.callerCtx.Err()
				} else if pass.ctx.Err() != nil || pass.resolveErr != nil || pass.resolved == nil || pass.resolved.ValidationFallback ||
					pass.resolved.Release.Info.ResolutionTier() < pass.profile.MinHeight {
					if pass.resolved != nil {
						pass.resolved.StagedHealth.Cancel()
					}
					pass.resolved, pass.resolveErr = held, nil
					pass.optimisticPick = pass.route.firstOptimistic
					pass.selector, pass.slotRelease = held.VersionSelector, held.Release.ID
					pass.trace.Winner, pass.trace.Err = held.Release.ID, ""
					pass.trace.Unverified, pass.trace.Downgrade = pass.route.first.Unverified, pass.route.first.Downgrade
					pass.trace.PlaybackReason = pass.route.first.PlaybackReason
				} else {
					held.StagedHealth.Cancel()
				}
			}
			pass.trace.Candidates = append(pass.route.first.Candidates, pass.trace.Candidates...)
			pass.trace.rankedOffset = len(pass.route.first.Candidates)
			pass.trace.Discovery = append(pass.route.first.Discovery, pass.trace.Discovery...)
			pass.trace.SearchDuration += pass.route.first.SearchDuration
			pass.trace.TotalDuration += pass.route.first.TotalDuration
		}
	}
	if pass.resolved != nil && (pass.req.Client.Protocol == "vela" || pass.failedPreference != "") {
		copy := *pass.resolved
		if pass.choiceReason == "" && core.IsExplicitVersionSlotSelector(pass.selector) && pass.slotRelease == pass.resolved.Release.ID {
			pass.choiceReason = "the version you picked"
		}
		copy.SelectionDetail = sourceSelectionDetail(&pass.trace, pass.req, pass.resolved, pass.choiceReason)
		copy.Release.RememberedVersion = pass.rememberedVersion
		if !pass.preferredOnly && pass.choiceReason == "" && copy.AutoSelectionReason == "" &&
			pass.trace.Pinned != copy.Release.ID && selectedBelow4K(&pass.trace, copy.Release, pass.requestedPreference) {
			copy.AutoSelectionReason = core.AutoSourceBelow4K
		}
		pass.resolved = &copy
	}
	pass.trace.TotalDuration += time.Since(pass.started)
	pass.trace.Queries, pass.trace.QueriesDropped = pass.queryLog.Queries()
	if pass.route != nil && pass.route.fallback {
		pass.trace.Queries = append(pass.route.first.Queries, pass.trace.Queries...)
		pass.trace.QueriesDropped += pass.route.first.QueriesDropped
	}
	if pass.resolved == nil && pass.route.retry(pass.ctx, pass.resolveErr) {
		pass.route.first = pass.trace
		if pass.route.more != nil {
			pass.route.more = pass.resolveErr // with what the next round can reuse
		}
		pass.route.failedPreference = pass.failedPreference
		pass.route.pinStatus = pass.trace.PinStatus
		return
	}
	if pass.resolved != nil {
		copy := *pass.resolved
		copy.ProfileIdentity = pass.profileIdentity
		copy.AllowScreenEncodeLimit = pass.allowScreenEncodeLimit && pass.choiceReason == "" && pass.trace.Pinned != copy.Release.ID
		pass.resolved = &copy
		pass.failedReleases = rejectedAttemptedReleaseIDs(&pass.trace, pass.resolved.Release.ID)
		// Use the original selector: a configured Auto slot can already
		// have been rewritten to a concrete release by this point.
		if pass.resolveErr == nil && core.IsAutoVersionSelector(pass.requestedPreference) && (!pass.preferredOnly || pass.requestedPreference != "") &&
			pass.choiceReason == "" && !pass.rememberedVersion && pass.trace.Pinned != pass.resolved.Release.ID &&
			!pass.req.Client.Download && pass.req.Client.BroadcastBitrateKbps == 0 && !core.DiscNavigation(pass.ctx) &&
			!channelAvailabilityCheck(pass.ctx) && pass.route.canCompareQuality(pass.ctx, pass.resolved, pass.profile) {
			pass.route.compareQuality, pass.route.first, pass.route.firstOptimistic = true, pass.trace, pass.optimisticPick
			pass.route.failedPreference, pass.route.pinStatus = pass.failedPreference, pass.trace.PinStatus
			return
		}
		// A Plex playQueue probe and its decision request are separate
		// foreground resolves. Preserve the verified first pick across that
		// short handoff just as we do for a speculative warm-up; the reuse
		// path re-ranks it under the current owner/client rules before use.
		if pass.shareWarmPick && pass.callerCtx.Err() == nil && (pass.warming || playbackSearch(pass.ctx)) {
			s.rememberWarmPick(pass.warmKey, pass.resolved, pass.trace.Unverified, pass.optimisticPick)
		}
	}
	if !core.IsSpeculative(pass.ctx) && !channelAvailabilityCheck(pass.ctx) {
		s.logPlayDecision(pass.ctx, &pass.trace)
	}
	pass.trace.Ceiling = s.explainCeiling(&pass.trace, pass.profile, pass.req)
	noteChooser(&pass.trace, pass.req)
	if pass.trace.Ceiling != "" && debuggate.Enabled(pass.ctx, s.logger()) {
		s.logger().Debug("resolver: below 4K", "title_key", pass.trace.TitleKey)
	}
	s.logResolveEnd(pass.ctx, &pass.trace, pass.resolved, pass.resolveErr)
	pass.trace.Outcome = resolveAttemptOutcome("resolve", pass.title, pass.trace, pass.resolveErr)
	recordCandidateOutcomes(&pass.trace)
	retained := pass.trace
	if pass.resolved == nil && !core.SourceRetryAt(pass.resolveErr).IsZero() {
		retained = compactTrace(pass.trace)
		retained.Candidates = slices.Clone(retained.Candidates)
		for i := range retained.Candidates {
			retained.Candidates[i].err = nil
		}
	}
	s.addTrace(retained)
	// Background searches keep one row per title (search_history.go).
	s.queueResolveHistory(pass.ctx, pass.trace, nil)
	s.emitResolveOutcome(pass.req, pass.profile, pass.trace, pass.resolved, pass.resolveErr)
}

// settleUnverified attaches alternates verified during this pass, or offers
// to continue checking when the health budget ran out.
func (pass *resolvePass) settleUnverified() {
	if pass.inconclusive == nil {
		return
	}
	if pass.resolved != nil {
		if payloads := pass.inconclusive.verifiedAlternates(pass.resolved.Alternates); len(payloads) > 0 {
			copy := *pass.resolved
			copy.VerifiedAlternates = payloads
			pass.resolved = &copy
		}
	}
	if errors.Is(pass.resolveErr, errHealthBudget) && pass.ctx.Err() == nil {
		pass.resolveErr = pass.inconclusive.continuation(pass.resolveErr, &pass.trace)
	}
}

// markVerifiedReuse says so when the result is the source an earlier request
// verified.
func (pass *resolvePass) markVerifiedReuse() {
	if pass.prepared == nil {
		return
	}
	if pass.resolved != nil && pass.resolved.HealthVerified && preparedMatchesRelease(pass.prepared, pass.resolved.Release) &&
		bytes.Equal(pass.resolved.NZB, pass.prepared.NZB) && slices.ContainsFunc(pass.trace.Candidates, func(c CandidateTrace) bool {
		return c.ReleaseID == pass.resolved.Release.ID && c.reusedVerified
	}) {
		pass.trace.PlaybackReason = verifiedReuseReason
		copy := *pass.resolved
		copy.SelectionDetail = verifiedReuseReason
		pass.resolved = &copy
	}
}

// cancelLosingChecks stops staged health checks of releases that did not win.
func (pass *resolvePass) cancelLosingChecks() {
	if pass.playChecks == nil {
		return
	}
	var winner *core.StagedHealth
	if pass.resolved != nil {
		winner = pass.resolved.StagedHealth
	}
	for _, check := range pass.besideSeries {
		select {
		case <-check.done:
			if stage := check.result.stagedHealth; stage != nil {
				pass.playChecks.noteStaged(stage) // one begun by the search has not
			}
		default: // kept running for later use
		}
	}
	pass.playChecks.cancelLosingStages(winner)
}

// closeEarlySearch stops the checks started while indexers were answering.
func (pass *resolvePass) closeEarlySearch() {
	if pass.early == nil {
		return
	}
	pass.early.close()
}

// handOffSearch leaves the search answers for the fallback pass.
func (pass *resolvePass) handOffSearch() {
	if !pass.shareDiscovery {
		return
	}
	pass.route.search = &usenetSearchHandoff{
		request: pass.search, results: pass.searchedRows, live: pass.early.live, first: pass.early.firstArrival(),
		coverage: pass.coverage, private: core.PrivateHashesFrom(pass.ctx).Hashes(),
	}
}

// stopTailSearch stops waiting for a search that is still running.
func (pass *resolvePass) stopTailSearch() {
	if pass.cancelTail != nil {
		pass.cancelTail()
	}
}

// reportSearchOutcome tells the caller what this pass proves about the title.
func (pass *resolvePass) reportSearchOutcome() {
	if !pass.reportsSearch {
		return
	}
	s := pass.s
	if pass.searchErr != nil || pass.coverage.Incomplete() || pass.ctx.Err() != nil {
		return
	}
	// Exclusion retries skip feed and library discovery, so their
	// subset must never overwrite the full pool's revision.
	if !pass.hasExclude {
		revision := s.notePoolRevision(pass.title.Key, pass.results)
		core.ReportRankedCandidatePool(pass.ctx, core.RankedCandidatePool{Revision: revision, Reusable: s.currentRescuePool(pass.search)})
	}
	if pass.route.retry(pass.ctx, pass.resolveErr) || pass.failedPreference != "" || !settledCandidateChecks(pass.trace.Candidates) {
		return
	}
	switch {
	case pass.resolveErr == nil && pass.resolved != nil && !pass.resolved.ValidationFallback && !pass.trace.Unverified:
		core.ReportCandidateSearchResult(pass.ctx, core.CandidateSearchFound)
	case pass.exhausted && (pass.route == nil || pass.route.qualityFallback == nil) &&
		errors.Is(pass.resolveErr, core.ErrNotAvailable) && !errors.Is(pass.resolveErr, core.ErrSourceUnavailable):
		core.ReportCandidateSearchResult(pass.ctx, core.CandidateSearchExhausted)
	}
}

// stopRescueHedge stops the rescue search that ran beside the primary checks
// and keeps what it found.
func (pass *resolvePass) stopRescueHedge() {
	if pass.hedge == nil {
		return
	}
	pass.cancelHedge()
	if found, ok := <-pass.hedge; ok {
		if found.path == rescueSkippedPath {
			pass.trace.Discovery = append(pass.trace.Discovery, DiscoveryTrace{Path: found.path, Rescue: true})
		} else if pass.shareDiscovery && len(found.releases) != 0 {
			pass.route.rescue = &found
		}
	}
}
