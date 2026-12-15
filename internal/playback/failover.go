package playback

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/iso"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/releasehealth"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type deferGenerationFillsKey struct{}
type unreadableInputRecoveryKey struct{}

func withDeferredGenerationFills(ctx context.Context) context.Context {
	return context.WithValue(ctx, deferGenerationFillsKey{}, true)
}

func generationFillsDeferred(ctx context.Context) bool {
	v, _ := ctx.Value(deferGenerationFillsKey{}).(bool)
	return v
}

// errSourceBroken marks a release whose articles went missing while it was
// being opened or probed.
var errSourceBroken = fmt.Errorf("playback: source broken: %w", core.ErrArticleMissing)

// errRequireRemux reports a completed failover that swapped the session to
// a healthy release whose bytes cannot continue the in-flight direct-play
// response: the response must end and the next decision/start is a remux.
var errRequireRemux = errors.New("playback: failover requires remux")

// ResumeInProgress reports whether the viewer has a saved position for this title.
func (m *Manager) ResumeInProgress(ctx context.Context, userID int64, key core.RatingKey) bool {
	if m.deps.State == nil {
		return false
	}
	status, err := m.deps.State.Get(ctx, userID, key)
	return err == nil && status.ViewOffset > 0
}

// preparedResolution reuses a compatible warm or saved source. During
// resume the saved source takes precedence over a new detail warm-up.
func (m *Manager) preparedResolution(ctx context.Context, s *session, profile core.QualityProfile, original, prefer string, continuing bool, holds *[]func()) (*core.Resolution, *probeCache, bool) {
	if s.caps.BroadcastReadyRelease != "" || s.offer.SameTier {
		return nil, nil, false
	}
	var res *core.Resolution
	var cached *probeCache
	fromResume := false
	takeWarm := func() {
		if warm := m.takeWarmResolution(ctx, s.ident, profile, s.caps, prefer, original, holds); warm != nil {
			res, cached = warm.res, warm.probe
			if m.titleReleaseRejected(ctx, s.ident.key, res.Release) {
				res, cached = nil, nil
			}
		}
	}
	if !continuing {
		takeWarm()
	}
	if res == nil {
		_, rechecksAuto := m.deps.Resolver.(preparedAutoRechecker)
		allowOldProfile := !continuing && rechecksAuto && !s.isKind() && !s.exact && isAutoVersionSelector(s.prefer) && isAutoVersionSelector(prefer) &&
			s.offlineOriginal == nil && !core.DiscNavigation(ctx) && s.caps.BroadcastBitrateKbps == 0 &&
			(!s.caps.Download || m.mayHaveLocalFile(ctx, core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user}))
		res = m.loadResumeResolution(ctx, s.ident.userID, s.ident.key, profile, s.caps, original, allowOldProfile)
		if res != nil {
			if prefer != "" && !isAutoVersionSelector(prefer) {
				if !res.MatchesVersion(prefer) {
					res = nil // a picked version wins over the remembered release
				}
			} else if !continuing && core.IsExplicitVersionSlotSelector(res.VersionSelector) {
				// An explicit non-Auto slot pick stays behind its own version slot
				// instead of replacing Auto, unless promoted by a remembered choice.
				if reader, ok := m.deps.Resolver.(viewerChoiceReader); !ok || s.title == nil || reader.ActiveViewerChoiceRelease(core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user, Prefer: prefer}) != res.Release.ID {
					res = nil
				}
			}
		}
		if res != nil {
			fromResume = true
			if cached == nil {
				// A restart drops the in-memory warm probe, but the resume
				// record's persisted probe and keyframe index survive it.
				cached = m.persistedProbe(ctx, s.ident.userID, s.ident.key, res.Release.ID, res.NZB)
			}
			var info core.MediaInfo
			if cached != nil {
				info = cached.info
			}
			if exceedsRuleHeight(s.caps.QualityRuleMaxHeight, res.Release, info) ||
				(cached != nil && s.caps.Download && !rememberedInfoCodecCurrent(info, s.caps)) {
				res, cached, fromResume = nil, nil, false
			}
		}
	}
	if res == nil && continuing {
		takeWarm()
	}
	if res != nil {
		if want := m.sourceOverrideID(s, s.caps, prefer); want != "" && res.Release.ID != want {
			return nil, nil, false
		}
	}
	if res != nil && m.videoOff(s.caps) {
		if cached != nil {
			if _, needs := m.sourceNeedsVideoTranscode(ctx, cached.info, s.caps); needs {
				return nil, nil, false
			}
		} else {
			capKbps := s.caps.MaxBitrateKbps
			if capKbps <= 0 && s.caps.Remote {
				capKbps = m.config().Transcode.RemoteMaxBitrateKbps
			}
			dur := time.Duration(0)
			if s.title != nil {
				dur = s.title.Runtime
			}
			if !rememberedCodecCurrent(res.Release, s.caps) || !sourceFitsBitrate(res.Release.Size, dur, 0, capKbps) {
				return nil, nil, false
			}
		}
	}
	// An eligible preferred release the session has not tried is resolved
	// before a warm or remembered source.
	if res != nil && (!m.sourceAllowedByAlwaysUsenet(res.Release) || !m.ownerPinAllows(s, res.Release.ID) || !m.preferenceAllows(s, res.Release.ID, nil) || !m.rememberedChoiceAllows(s, res.Release.ID) || slices.Contains(s.caps.BroadcastExclude, res.Release.ID) || !m.channelSourceAllowed(s, res.Release) || m.titleReleaseRejected(ctx, s.ident.key, res.Release)) {
		return nil, nil, false
	}
	offer := core.PlaybackVersionOffer(ctx, prefer)
	if res != nil && ((!s.exact && m.isReleaseStale(s.ident.key, res.Release.ID)) ||
		(core.IsExplicitVersionSlotSelector(prefer) && offer.ID != "" && offer.ID != res.Release.ID)) {
		return nil, nil, false
	}
	if res != nil && (!m.rememberedReleaseMatchesTitle(ctx, res.Release, s.title) || !payloadMatchesTitle(res.NZB, s.title)) {
		// An older stored/warmed selection may predate the series identity
		// gate. Do not reuse a same-named reboot for this show's episode.
		// A current offer can still be valid even when the stored payload is
		// wrong. Only drop the stale preference when there is no current offer.
		if s.prefer == res.Release.ID && offer.ID == "" {
			s.prefer, s.exact = "", false
		}
		return nil, nil, false
	}
	if fromResume && res != nil && s.caps.Protocol == "vela" && isAutoVersionSelector(prefer) && !m.hasAuthoritativeAutoChoice(s, res.Release.ID) {
		copy := *res
		copy.AutoSelectionReason = core.AutoResumeSource
		res = &copy
	}
	if res != nil && res.PreferenceUsed == "" && isAutoVersionSelector(prefer) {
		// A stored source of the eligible preferred release is the
		// preference in use: an open failure reports on the pin, as after
		// a resolve that selected it.
		if id, eligible := m.preferredRelease(s); eligible && id == res.Release.ID {
			copy := *res
			copy.PreferenceUsed = id
			res = &copy
		}
	}
	return res, cached, fromResume
}

type preparedAutoRechecker interface {
	RecheckPreparedAuto(context.Context, core.ResolveRequest, *core.Resolution) (*core.Resolution, error)
}

type prepareSourceReadyKey struct{}

const maxMoreCandidatePasses = 8

// openInitial finds and opens the first release of a session: the stored
// resume release when it was resolved for the same profile, else the
// resolver's answer, moving to the next candidate when a release fails.
func (m *Manager) openInitial(ctx context.Context, s *session, profile core.QualityProfile) (*generation, error) {
	return m.selectInitial(ctx, s, profile, nil)
}

func (m *Manager) selectInitialSource(ctx context.Context, s *session, profile core.QualityProfile, admit func(*generation) error) (selected *generation, err error) {
	ctx = core.WithOnDemandPlay(releasehealth.WithPlayback(ctx), s.addonPlay)
	// Health checks of this selection warm the open and probe of a release
	// whose plan is ready while its sample still runs (early_warm.go).
	warmOpening := s.caps.Protocol == "vela" && core.ExplicitPlay(ctx) && !core.DiscNavigation(ctx)
	ctx, warms := m.withEarlyWarms(ctx, warmOpening)
	defer warms.close()
	original := m.titleOriginalLanguage(s.title)
	isSlot := core.IsExplicitVersionSlotSelector(s.prefer)
	var slotAudioFallback string
	auto := !s.exact && isAutoVersionSelector(s.prefer)
	hdrAuto := s.caps.Protocol == "vela" && (s.caps.DolbyVision && profile.AllowDolbyVision || s.caps.HDR10 && profile.AllowHDR)
	wanted, _ := m.wantedAudioLanguages(s, profile)
	if s.offer.Release.ID != "" {
		offer := s.offer
		if len(offer.Info.Streams) == 0 {
			offer.Info, _ = m.CachedReleaseProbe(offer.Release)
		}
		s.versionFallback = releasepolicy.NewVersionFallback(offer, wanted)
	}
	var audioSearch *core.AudioSearch
	var evidence searchEvidence
	_, supportsAudioVerdicts := m.deps.Resolver.(candidateRevisioner)
	if auto && len(wanted) > 0 && supportsAudioVerdicts {
		ctx = withSearchEvidence(ctx, &evidence)
	}
	// A prepared source carries no evidence about the current candidate pool.
	var searchScope audioFallbackScope
	searchScopeOK, checkedAudioPool, reuseAudioVerdict := false, false, false
	if auto && (len(wanted) != 0 || len(profile.ReleaseRules) != 0) {
		ctx, audioSearch = core.WithAudioSearch(ctx, func(rel core.Release) bool {
			info, ok := m.CachedReleaseProbe(rel)
			return ok && len(releasepolicy.ProbedAudioLanguages(info.Streams)) > 0 &&
				(probedRequiredAudioRejection(profile, s.title, rel, info, false) != "" ||
					!m.probedAudioAcceptable(s, profile, info))
		})
		if len(wanted) > 0 && original != "" && releaseparse.LanguageMatch(wanted[0], original) == releaseparse.LanguageNoMatch {
			audioSearch.SetPreference(func(rel core.Release, info core.MediaInfo) core.AudioEvidence {
				return audioLanguageEvidenceFor(rel, info, wanted[:1], original)
			})
		}
	}
	if pref, _ := m.preferredRelease(s); true {
		s.mu.Lock()
		if s.preference != pref {
			s.preference, s.preferenceFailed = pref, false
		}
		s.mu.Unlock()
	}
	resuming := auto && !s.caps.Download && s.caps.BroadcastBitrateKbps == 0 && !core.DiscNavigation(ctx) &&
		m.resume != nil && m.ResumeInProgress(ctx, s.ident.userID, s.ident.key)
	var warmHolds []func()
	defer func() {
		for _, release := range warmHolds {
			release()
		}
	}()
	res, cached, fromResume := m.preparedResolution(ctx, s, profile, original, s.prefer, resuming, &warmHolds)
	resumeRelease := ""
	if resuming && fromResume {
		resumeRelease = res.Release.ID
	}
	if res == nil && !hdrAuto && s.prefer != "" && !s.exact && !isSlot {
		if auto, facts, remembered := m.preparedResolution(ctx, s, profile, original, "", false, &warmHolds); auto != nil && !prefersFreshQualitySource(s, auto, facts) {
			// Resolve only the explicit pick. Resolving a fresh automatic
			// fallback would health-check a source we then discard in favour
			// of the already checked remembered source below.
			pick, err := m.deps.Resolver.Resolve(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user, Prefer: s.prefer, PreferredOnly: true, PlayedRelease: auto.Release.ID, Exclude: auto.FailedReleases})
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil && pick != nil && pick.MatchesVersion(s.prefer) {
				res = pick
			} else if err == nil || errors.Is(err, core.ErrNotAvailable) {
				res, cached, fromResume = auto, facts, remembered
				reason := "picked version failed availability checks"
				if err != nil {
					reason = err.Error()
				}
				m.notePreferenceStale(ctx, s, auto.Release.ID, reason)
			} else {
				return nil, err
			}
		}
	}
	// Re-rank cache hits before opening their payload. Keep the prepared
	// source as a fallback if the better known release cannot be opened.
	// A raced warm source already has a selection. Open it under Play's
	// admission rules before asking the resolver for any replacements.
	race := warmRaceFrom(ctx)
	racedWarm := res != nil && !fromResume && (ctx.Value(warmOpenWinnerKey{}) != nil ||
		race != nil && race.resolution != nil && race.resolution.Release.ID == res.Release.ID)
	var preparedFallback *core.Resolution
	var preparedFacts *probeCache
	var preparedResume bool
	var recheckLocalFallback bool
	var preparedTried []string
	slowPrepared := auto && res != nil && !racedWarm && s.offlineOriginal == nil && !s.caps.Download &&
		s.caps.BroadcastBitrateKbps == 0 && !core.DiscNavigation(ctx) &&
		m.rememberedSourceSlow(s.ident.key, res.Release.ID) && !m.hasAuthoritativeAutoChoice(s, res.Release.ID)
	if slowPrepared {
		preparedFallback, preparedFacts, preparedResume = res, cached, fromResume
		preparedTried = []string{res.Release.ID}
		res, cached, fromResume = nil, nil, false
	}
	profileChanged := res != nil && res.ProfileIdentity != "" && res.ProfileIdentity != profileKey(profile)
	if res != nil && !s.exact && !profileChanged {
		preparedTried = slices.Clone(res.FailedReleases)
		if id := res.PreferenceFailed; id != "" && !slices.Contains(preparedTried, id) {
			preparedTried = append(preparedTried, id)
		}
	}
	if auto && res != nil && !racedWarm && resumeRelease == "" && s.offlineOriginal == nil && !core.DiscNavigation(ctx) &&
		s.caps.BroadcastBitrateKbps == 0 && !m.ownerChoiceCovers(s, res.Release.ID) &&
		(!s.caps.Download || m.mayHaveLocalFile(ctx, core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user})) {
		if checker, ok := m.deps.Resolver.(preparedAutoRechecker); ok && !s.isKind() {
			u := m.effectiveResolveUser(ctx, s.user)
			req := core.ResolveRequest{Title: s.title, Client: s.caps, User: &u, Prefer: s.prefer, Exclude: slices.Clone(preparedTried)}
			m.mu.Lock()
			for _, id := range m.staleReleasesLocked(s.ident.key, m.now()) {
				if !slices.Contains(req.Exclude, id) {
					req.Exclude = append(req.Exclude, id)
				}
			}
			for id := range m.openFailures[s.ident.key] {
				if !slices.Contains(req.Exclude, id) {
					req.Exclude = append(req.Exclude, id)
				}
			}
			m.mu.Unlock()
			resolveCtx := releasehealth.WithLookupBudget(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback))
			next, recheckErr := resolveWithSearchEvidence(resolveCtx, func(ctx context.Context) (*core.Resolution, error) {
				return checker.RecheckPreparedAuto(ctx, req, res)
			})
			if recheckErr == nil && next != nil {
				preparedTried = append(preparedTried, next.FailedReleases...)
				if next.PreferenceFailed != "" && !slices.Contains(preparedTried, next.PreferenceFailed) {
					preparedTried = append(preparedTried, next.PreferenceFailed)
				}
				if next.Release.ID == res.Release.ID {
					// Keep the warmed probe when the resolver returned the same payload.
					if !bytes.Equal(next.NZB, res.NZB) {
						cached = nil
					}
				} else {
					if !profileChanged && !slices.ContainsFunc(next.Alternates, func(alt core.Release) bool { return alt.ID == res.Release.ID }) {
						preparedFallback, preparedFacts, preparedResume = res, cached, fromResume
						recheckLocalFallback = next.Release.GrantedLocalFile()
					}
					cached = nil
				}
				res, fromResume = next, fromResume && cached != nil
			} else if profileChanged {
				// The current profile did not admit the old source.
				res, cached, fromResume = nil, nil, false
			} else {
				copy := *res
				copy.SelectionDetail = "the new source check could not confirm a replacement, so playback reused the prepared release"
				res = &copy
			}
		} else if ranker, ok := m.deps.Resolver.(interface {
			BetterPreparedReleases(context.Context, core.ResolveRequest, core.QualityProfile, *core.Resolution, core.MediaInfo) []core.Release
		}); ok && !m.hasAuthoritativeAutoChoice(s, res.Release.ID) {
			u := m.effectiveResolveUser(ctx, s.user)
			req := core.ResolveRequest{Title: s.title, Client: s.caps, User: &u}
			var facts core.MediaInfo
			if cached != nil {
				facts = cached.info
			}
			if better := ranker.BetterPreparedReleases(ctx, req, profile, res, facts); len(better) > 0 {
				var attempted []string
				tryCtx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
				limit := 1
				if s.caps.PreferredSourceHeight >= 720 {
					limit = min(4, len(better))
				}
				next, searchErr := m.nextResolutionTracking(tryCtx, s, &attempted, nil, better[:limit], searchKnownAlternates)
				if errors.Is(tryCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
					m.log.Warn("prepared source upgrade exhausted startup budget", "session", s.id, "candidates", limit)
				}
				cancel()
				if searchErr == nil && next != nil {
					preparedFallback, preparedFacts, preparedResume = res, cached, fromResume
					next.VersionSelector = res.VersionSelector
					// Retain the original failover pool if we adopt the new source.
					next.Alternates = append([]core.Release{res.Release}, res.Alternates...)
					next.Alternates = slices.DeleteFunc(next.Alternates, func(r core.Release) bool { return r.ID == next.Release.ID })
					res, cached, fromResume = next, nil, false
				}
			}
		}
	}
	// Warm-up and its admission recheck are part of the same source
	// selection. Keep their failures out of later startup and redecisions.
	if res != nil {
		for _, id := range preparedTried {
			m.noteStaleRelease(s.ident.key, id, s.title, res.Release.ID, "failed validation during source preparation")
		}
	}
	tried := preparedTried
	defer func() {
		if err == nil {
			return
		}
		var first string
		for _, id := range tried {
			if id == "" {
				continue
			}
			if first == "" {
				first = id
			} else if id != first {
				err = otherCopiesTriedError{err}
				return
			}
		}
	}()
	var (
		audioRejected    []core.Release
		alternates       []core.Release
		lastErr          error
		fallbackGen      *generation
		fallbackBurned   bool
		fallbackLanguage string
		lastCapErr       error
		// capFallbackAttempted: the resolver returned its last unverified
		// candidate after bounded validation.
		capFallbackAttempted bool
		// searchIncomplete: the audio-language search stopped short of the
		// whole candidate set (probe or validation budget, or a transient
		// open failure), so its fallback verdict must not be cached.
		searchIncomplete   bool
		wrongContentSkips  int
		unknownAudioProbes int
		// allUncached: every release that failed to open was a torrent
		// no debrid account could serve (uncached, blocked, add refused).
		allUncached = true
	)
	defer func() {
		if fallbackGen != nil {
			m.dropGeneration(fallbackGen)
		}
	}()
	rt := newRuntimeTracker(func(g *generation, res *core.Resolution) bool {
		info := g.infoSnapshot()
		if s.offlineOriginal == nil && m.videoOff(s.caps) {
			if _, needs := m.sourceNeedsVideoTranscode(ctx, info, s.caps); needs {
				return false
			}
		}
		if s.caps.BroadcastBitrateKbps > 0 {
			file := res.Release
			file.Size, file.Info.FullSeason = info.Size, false
			if video := info.Video(); video != nil {
				file.Info.Height = max(file.Info.Height, core.ResolutionTier(video.Width, video.Height))
			}
			if !m.channelSourceAllowed(s, file) {
				return false
			}
		}
		if m.knownHardSubbed(ctx, g) && m.hardSubtitleBlocked(ctx, res.Release) {
			return false
		}
		if auto && probedRequiredAudioRejection(profile, s.title, res.Release, info, false) != "" {
			return false
		}
		return true
	})
	defer rt.close(m)
	rt.onRejected = func(r core.Release) {
		m.notePreferredOpenFailure(ctx, s, r.ID, r.ID, fmt.Errorf("probe %s: %w: runtime doesn't match this title", r.Name, core.ErrReleaseRejected))
	}
	var usenetLimitErr error
	defer func() {
		if selected == nil && usenetLimitErr != nil && ctx.Err() == nil && searchExhausted(err) {
			err = usenetLimitErr
		}
	}()
	adoptInitial := func(g *generation, extraTried ...string) (*generation, error) {
		if race := warmRaceFrom(ctx); race != nil {
			race.winner.CompareAndSwap(warmRacePending, warmRacePlay)
			if race.winner.Load() == warmRaceWarm {
				m.dropGeneration(g)
				return nil, context.Canceled
			}
		}
		admitted := false
		if s.offlineOriginal == nil && len(audioRejected) == 0 && g.releaseID() != resumeRelease {
			if alt := m.preferVideoCopy(ctx, s, profile, g, tried); alt != nil {
				var err error
				if admit != nil {
					err = admit(alt)
				}
				if err == nil {
					m.dropGeneration(g)
					g, admitted = alt, true
				} else {
					m.dropGeneration(alt)
					if !errors.Is(err, core.ErrStreamLimit) {
						m.dropGeneration(g)
						return nil, err
					}
				}
			}
		}
		if admit != nil && !admitted {
			if err := admit(g); err != nil {
				m.dropGeneration(g)
				return nil, err
			}
		}
		rt.commitPendingRejections(m.ctx, m, s)
		if s.offer.SameTier {
			m.recordTimeline(s, versionCopyTimelineEvent())
		}
		s.mu.Lock()
		s.tried = append(s.tried, tried...)
		s.tried = append(s.tried, extraTried...)
		// A session that fell back from its preferred release stays on its
		// fallback and never jumps back to the preference.
		s.notePreferenceLocked(s.preference, g.releaseID())
		s.mu.Unlock()
		g.historyReason = g.res.SelectionDetail
		if g.historyReason == "" {
			g.historyReason = g.res.QualityFallback
		}
		if len(tried)+len(extraTried) > 0 {
			g.historyFailover = true
			if lastErr != nil {
				g.historyReason = "An earlier release failed playback checks: " + OwnerError(lastErr)
			} else if g.historyReason == "" {
				g.historyReason = "An earlier release failed playback checks"
			}
		}
		if g.res.AutoSelectionReason == core.AutoEncoderBusy || g.res.AutoSelectionReason == core.AutoEncoderDisabled {
			g.historyFailover = true
			g.historyReason = g.res.SelectionDetail
		}
		if s.offlineOriginal == nil {
			m.startGenerationFills(g.ctx, g)
		}
		if g.res != nil && (s.caps.Protocol == "vela" || g.res.SelectionDetail != "" || len(tried) > 0) {
			m.recordSourceSelection(s, g, profile, tried)
		}
		return g, nil
	}
	// adoptFallback plays the held fallback. settled is true only when the
	// search ran to the end of the candidate set; only then is the verdict
	// remembered.
	adoptFallback := func(settled bool, extraTried ...string) (*generation, error) {
		g := fallbackGen
		fallbackGen = nil
		if fallbackLanguage != "" {
			m.selectAudioFallback(ctx, s, g, fallbackLanguage)
			if settled && !searchIncomplete && !evidence.transient.Load() && !evidence.coverage.Incomplete() && !capFallbackAttempted && lastCapErr == nil && !audioSearch.Exhausted() &&
				ctx.Err() == nil && !fallbackBurned && g != nil && g.res != nil && g.res.Release.ID != "" {
				// The verdict belongs to the candidate set the search saw. If
				// the set changed before adoption, the search is stale.
				if now, ok := m.audioFallbackScope(s, wanted); ok && searchScopeOK && now == searchScope {
					m.rememberAudioFallback(s.ident.key, s.profileKey, searchScope, g.res.Release.ID)
				}
			}
		}
		return adoptInitial(g, extraTried...)
	}
	adoptRuntimeFallback := func(extraTried ...string) (*generation, error) {
		g, fRes, med, disagree, ok := rt.takeFallback()
		if !ok {
			return nil, nil
		}
		m.recordConsensusRuntime(m.ctx, s.title, med)
		for _, r := range disagree {
			if err := m.rejectRuntimeRelease(m.ctx, s, r); err != nil {
				m.log.Debug("persist runtime rejection failed", "key", s.title.Key, "release", r.ID, "err", err)
			}
			m.rememberOpenFailure(s, r, core.ErrReleaseRejected)
			rt.rejected(r)
		}
		m.log.Info("probed runtime consensus overrides catalogue runtime",
			"session", s.id, "release", fRes.Release.Name, "consensus", med, "catalogue", s.title.Runtime, "fallback", true)
		return adoptInitial(g, extraTried...)
	}
	fallback := func(size int64) core.MediaInfo {
		info := EstimateInfo(s.title, s.caps, profile)
		info.Size = size
		return info
	}
	if res != nil && preparedFallback == nil {
		msg := "Reused prepared release " + releaseLabel(res.Release)
		if fromResume {
			msg = "Reused remembered release " + releaseLabel(res.Release)
		}
		m.recordTimeline(s, TimelineEvent{
			Kind:    "resolve",
			Level:   "info",
			Message: msg,
			Detail:  timelineCandidateDetail(res.Release, len(res.Alternates)),
		})
	}
	openCtx := withDeferredGenerationFills(ctx)
	if !s.exact {
		openCtx = withRuntimeTracker(openCtx, rt)
	}
	morePasses := 0
	continuing := false
	var continuation *core.ValidationContinuation
	var verifiedAlternates map[string][]byte
	var videoCopyAlternates map[string]bool
	if res != nil {
		videoCopyAlternates = res.VideoCopyAlternates
	}
	alternateOrder := func(a, b core.Release) int {
		return initialAlternateOrder(s, videoCopyAlternates, a, b)
	}
	var cooldown core.EarliestSourceCooldown
	openFailuresSettled := true
	noteOpenCooldown := func(err error) {
		cooldown.Add(err)
		openFailuresSettled = openFailuresSettled && settledCooldownCandidate(err)
	}
	for attempt := 0; (m.attemptAllowed(attempt) || res == nil && preparedFallback != nil) && ctx.Err() == nil && !audioSearch.Exhausted(); attempt++ {
		if slowPrepared && (capFallbackAttempted || !m.attemptAllowed(attempt)) {
			slowPrepared, capFallbackAttempted = false, false
			alternates = nil
		}
		if capFallbackAttempted {
			alternates = slices.DeleteFunc(slices.Clone(alternates), func(alt core.Release) bool {
				return len(verifiedAlternates[alt.ID]) == 0
			})
			if len(alternates) == 0 {
				break
			}
		}
		if videoCopyAlternates == nil {
			alternates = s.orderFallbackQuality(alternates)
		} else if !slices.IsSortedFunc(alternates, alternateOrder) {
			alternates = slices.Clone(alternates)
			slices.SortStableFunc(alternates, alternateOrder)
		}
		alternateCtx := context.WithValue(openCtx, verifiedAlternatesKey{}, verifiedAlternates)
		if videoCopyAlternates != nil {
			alternateCtx = context.WithValue(alternateCtx, initialVideoCopyKey{}, videoCopyAlternates)
		}
		if len(verifiedAlternates) > 0 && auto {
			alternates = slices.Clone(alternates)
			slices.SortStableFunc(alternates, func(a, b core.Release) int {
				switch {
				case videoCopyAlternates[a.ID] != videoCopyAlternates[b.ID]:
					return alternateOrder(a, b)
				case len(verifiedAlternates[a.ID]) > 0 && len(verifiedAlternates[b.ID]) == 0:
					return -1
				case len(verifiedAlternates[a.ID]) == 0 && len(verifiedAlternates[b.ID]) > 0:
					return 1
				default:
					return 0
				}
			})
		}
		if !slowPrepared && !capFallbackAttempted && res == nil && preparedFallback != nil && (!hdrAuto || len(alternates) == 0) {
			localAlternate := auto && slices.ContainsFunc(alternates, func(r core.Release) bool {
				return r.GrantedLocalFile() && !slices.Contains(tried, r.ID)
			})
			copyAlternate := slices.ContainsFunc(alternates, func(r core.Release) bool {
				return videoCopyAlternates[r.ID] && !slices.Contains(tried, r.ID)
			})
			if !recheckLocalFallback && !localAlternate && !copyAlternate {
				res, cached, fromResume = preparedFallback, preparedFacts, preparedResume
				preparedFallback = nil
			}
			recheckLocalFallback = false
		}
		if audioSearch.Remaining() < 0 && res == nil && attempt > 0 && s.offlineOriginal == nil && !s.exact && (s.prefer == "" || isSlot) && m.deps.FetchNZB != nil &&
			s.caps.BroadcastReadyRelease == "" && !s.isKind() && fallbackGen == nil && (len(alternates) >= 2 || len(verifiedAlternates) > 0 && len(alternates) > 0) {
			maxBudget := 0
			if m.opts.MaxAttempts > 0 {
				maxBudget = m.opts.MaxAttempts - attempt
			}
			out := m.raceInitialAlternates(alternateCtx, s, profile, tried, audioRejected, alternates, fallback, failoverRaceWidth, maxBudget)
			tried = append(tried, out.failed...)
			if out.cooldown != nil {
				cooldown.Add(out.cooldown)
			}
			openFailuresSettled = openFailuresSettled && !out.unsettled
			if isSlot && s.offer.Release.ID == "" {
				reason := "failed to open during picked version failover"
				if out.lastErr != nil {
					reason = out.lastErr.Error()
				}
				for _, failedID := range out.staleFailed {
					m.noteStaleRelease(s.ident.key, failedID, s.title, "", reason)
				}
			}
			audioRejected = append(audioRejected, out.audioRejected...)
			if out.g != nil {
				out.g.res.Alternates = withoutTried(alternates, append(slices.Clone(tried), out.g.releaseID()))
				g, err := adoptInitial(out.g)
				if !errors.Is(err, core.ErrStreamLimit) || ctx.Err() != nil {
					return g, err
				}
				usenetLimitErr, searchIncomplete, allUncached = err, true, false
				// The race canceled the other opens when it found a winner.
				// Keep those candidates eligible for the next attempt.
				tried = append(tried, out.g.releaseID())
				attempt += out.attempted
				continue
			}
			alternates = out.remaining
			if out.fallbackGen != nil {
				fallbackGen = out.fallbackGen
				fallbackGen.res.Alternates = withoutTried(alternates, append(slices.Clone(tried), fallbackGen.releaseID()))
				fallbackBurned = out.fallbackBurned
				if out.audioFallback && len(wanted) > 0 {
					fallbackLanguage = wanted[0]
					audioSearch.Start()
				}
			}
			if out.databaseErr != nil {
				if fallbackGen != nil {
					return adoptFallback(false)
				}
				return nil, preparingOpen(out.databaseErr)
			}
			if ctx.Err() != nil {
				break
			}
			if out.attempted > 0 {
				allUncached = allUncached && out.allUncached
				if out.lastErr != nil {
					lastErr = out.lastErr
					if !settledOpenFailure(out.lastErr) {
						searchIncomplete = true
					}
				}
				attempt += out.attempted - 1
				continue
			}
		}
		if res == nil {
			fromResume = false
			var err error
			if len(audioRejected) > 0 {
				alternates = m.audioSearchAlternates(audioSearch, wanted, fallbackLanguage, original, alternates)
			}
			resolveCtx := context.WithValue(ctx, verifiedAlternatesKey{}, verifiedAlternates)
			if len(tried) > 0 {
				resolveCtx = context.WithValue(core.WithDebridFailover(resolveCtx), initialAlternateSearchKey{}, true)
			}
			if continuing {
				resolveCtx = core.WithValidationPass(resolveCtx, continuation, morePasses == maxMoreCandidatePasses)
			}
			var rankedPool core.RankedCandidatePool
			checkAudioPool := !checkedAudioPool && auto && len(wanted) > 0 && supportsAudioVerdicts && len(tried) == 0 && len(alternates) == 0
			if checkAudioPool {
				checkedAudioPool = true
				resolveCtx = core.WithRankedCandidatePool(resolveCtx, func(pool core.RankedCandidatePool) { rankedPool = pool })
			}
			evidence.exhausted = false
			mode := searchAllAlternates
			if capFallbackAttempted {
				mode = searchKnownAlternates
			}
			if slotAudioFallback != "" {
				mode = searchAutoLanguageFallback
			}
			res, err = m.nextResolutionTracking(resolveCtx, s, &tried, audioRejected, alternates, mode)
			if mode == searchAllAlternates && s.offer.Release.ID == "" && !s.caps.Download &&
				s.offlineOriginal == nil && ctx.Err() == nil && errors.Is(err, core.ErrVersionLanguageMissing) {
				if lang := core.VersionSlotLanguage(s.prefer); lang != "" {
					slotAudioFallback = lang
					alternates = nil
					attempt--
					continue
				}
			}
			if transientDatabaseOpen(err) {
				return nil, preparingOpen(err)
			}
			if capFallbackAttempted && err != nil {
				break
			}
			continuing, continuation = false, nil
			if err == nil && rankedPool.Revision != "" {
				searchScope, searchScopeOK = m.audioFallbackScope(s, wanted)
				searchScopeOK = searchScopeOK && searchScope.revision == rankedPool.Revision
				reuseAudioVerdict = rankedPool.Reusable
			}
			if err == nil && attempt == 0 && s.prefer != "" && !s.exact && !isSlot && !res.MatchesVersion(s.prefer) {
				m.notePreferenceStale(ctx, s, res.Release.ID, "picked version was unavailable; resolver selected Auto")
			}
			if err != nil {
				if errors.Is(err, core.ErrPreparing) {
					return nil, preparingOpen(err)
				}
				if errors.Is(err, core.ErrMoreCandidates) && ctx.Err() == nil && morePasses < maxMoreCandidatePasses {
					morePasses++
					continuing = true
					lastCapErr = err
					searchIncomplete = true
					if errors.As(err, &continuation) {
						lastCapErr = continuation.Cause
					}
					alternates = nil
					attempt--
					continue
				}
				if preparedFallback != nil && ctx.Err() == nil {
					slowPrepared = false
					alternates = nil
					continue
				}
				if !errors.Is(ctx.Err(), context.Canceled) && m.ctx.Err() == nil {
					if fallbackGen != nil {
						return adoptFallback(evidence.exhausted && searchExhausted(err))
					}
					if g, aerr := adoptRuntimeFallback(); g != nil || aerr != nil {
						return g, aerr
					}
				}
				if ctx.Err() != nil {
					if lastErr != nil && cancellationOnly(err) {
						return nil, lastErr
					}
					return nil, err
				}
				rt.commitPendingRejections(m.ctx, m, s)
				m.recordTimeline(s, TimelineEvent{
					Kind:    "resolve",
					Level:   "warn",
					Failing: true,
					Message: "Release search failed",
					Detail:  OwnerError(err),
				})
				var exhausted *core.PlaybackCooldownError
				if errors.As(err, &exhausted) && openFailuresSettled {
					cooldown.Add(exhausted)
					return nil, cooldown.Failure()
				}
				if openFailuresSettled && (errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrNoSources) || errors.Is(err, core.ErrNotCached)) {
					if cooled := cooldown.Failure(); cooled != nil {
						return nil, cooled
					}
				}
				if s.exact && !core.DiscNavigation(ctx) && errors.Is(err, core.ErrNotCached) && !errors.Is(err, core.ErrDownloadQueued) &&
					!errors.Is(err, core.ErrDownloadRefused) && !errors.Is(err, core.ErrDownloadLimit) {
					return nil, s.pickedVersionUnavailable(err, true)
				}
				if s.offer.Release.ID != "" && !core.DiscNavigation(ctx) && !errors.Is(err, core.ErrNotCached) && (errors.Is(err, core.ErrVersionUnavailable) || errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrMoreCandidates)) {
					return nil, s.pickedVersionUnavailable(err, false)
				}
				var pinErr *core.PinnedReleaseError
				if errors.As(lastErr, &pinErr) && errors.Is(err, core.ErrNotAvailable) {
					return nil, lastErr
				}
				if errors.Is(lastErr, frontend.ErrTrackSourceUnavailable) {
					return nil, lastErr
				}
				if lastErr != nil && errors.Is(err, core.ErrNotAvailable) {
					// A later search can run out of candidates after an
					// earlier release failed to open.
					var noMatch *core.NoProfileReleaseError
					if errors.As(err, &noMatch) || errors.Is(err, core.ErrNoCopyFound) {
						err = core.ErrNotAvailable
					}
					if errors.Is(err, core.ErrVideoTranscodingDisabled) {
						return nil, err
					}
					var reqLang *core.RequiredAudioLanguageError
					if errors.As(err, &reqLang) {
						return nil, err
					}
					if errors.Is(lastErr, core.ErrVideoTranscodingDisabled) {
						return nil, fmt.Errorf("%w: %w", err, lastErr)
					}
					if errors.As(lastErr, &reqLang) {
						return nil, fmt.Errorf("%w: %w", err, reqLang)
					}
					if errors.Is(lastErr, core.ErrDebridAuth) {
						return nil, fmt.Errorf("%w (last failure: %v): %w", err, lastErr, core.ErrDebridAuth)
					}
					if !errors.Is(err, core.ErrNotCached) && !errors.Is(err, core.ErrNoSources) {
						switch {
						case errors.Is(lastErr, context.DeadlineExceeded):
							return nil, fmt.Errorf("%w (last failure: %v): %w", err, lastErr, context.DeadlineExceeded)
						case errors.Is(lastErr, core.ErrSourceUnavailable), errors.Is(lastErr, core.ErrArticleMissing), errors.Is(lastErr, core.ErrArticleCorrupt), errors.Is(lastErr, core.ErrReleaseRejected):
							return nil, fmt.Errorf("%w (last failure: %v): %w", err, lastErr, core.ErrSourceUnavailable)
						}
					}
					return nil, fmt.Errorf("%w (last failure: %v)", err, lastErr)
				}
				return nil, err
			}
		}
		if res.VideoCopyAlternates != nil {
			videoCopyAlternates = res.VideoCopyAlternates
		}
		if len(res.VerifiedAlternates) > 0 {
			verifiedAlternates = res.VerifiedAlternates
		}
		capFallbackAttempted = capFallbackAttempted || res.ValidationFallback
		if s.caps.BroadcastReadyRelease != "" && cached == nil {
			cached = m.persistedProbe(ctx, s.ident.userID, s.ident.key, res.Release.ID, res.NZB)
		}
		if slotAudioFallback != "" {
			copy := *res
			copy.AudioFallbackVersion = s.prefer
			res = &copy
		}
		if s.exact && !res.AcceptsVersion(s.prefer) {
			return nil, fmt.Errorf("%w: %w", core.ErrNotAvailable, core.ErrSourceChanged)
		}
		s.setAlternateMeta(res)
		if len(res.NZB) > 0 {
			copy := *res
			copy.Release.SourceHash = fmt.Sprintf("%x", sha256.Sum256(res.NZB))
			res = &copy
		}
		pinned := m.ownerChoiceCovers(s, res.Release.ID)
		strictPin := pinned && !m.ownerPinAllows(s, "")
		if !pinned && (m.titleReleaseRejected(ctx, s.ident.key, res.Release) || (auto && audioExcluded(audioRejected, res.Release))) {
			if auto && !slices.Contains(tried, res.Release.ID) {
				attempt--
			}
			tried = append(tried, res.Release.ID)
			alternates = res.Alternates
			res, cached, fromResume = nil, nil, false
			continue
		}
		if !pinned && m.releaseNamesakeRejected(ctx, s, res.Release) {
			// Reported identifiers name the namesake title, not this one.
			m.markBad(res.Release.ID, "release names the other title")
			if auto && !slices.Contains(tried, res.Release.ID) {
				attempt--
			}
			tried = append(tried, res.Release.ID)
			alternates = res.Alternates
			res, cached, fromResume = nil, nil, false
			continue
		}
		if cached == nil {
			cached = m.persistedProbe(ctx, s.ident.userID, s.ident.key, res.Release.ID, res.NZB)
		}
		needsAudioProbe := false
		if !s.exact && !pinned {
			if langs, unverified := candidateNeedsAudioVerification(profile, s.title, res.Release); unverified {
				if unknownAudioProbes >= maxUnknownAudioProbes {
					if reqLang := normalizedProfileLanguage(profile); reqLang != "" && strings.EqualFold(langs[0], reqLang) {
						lastErr = &core.RequiredAudioLanguageError{Language: releaseparse.LanguageDisplayName(reqLang)}
					} else {
						lastErr = fmt.Errorf("audio is not in the profile's language (%s)", langs[0])
					}
					searchIncomplete = true // probe budget spent; later candidates went unchecked
					allUncached = false
					if auto && !slices.Contains(tried, res.Release.ID) {
						attempt--
					}
					tried = append(tried, res.Release.ID)
					alternates = res.Alternates
					res, cached, fromResume = nil, nil, false
					continue
				}
				unknownAudioProbes++
				needsAudioProbe = true
			}
		}
		if res.PreferenceUsed != "" {
			rt.tryingPreferred(res.PreferenceUsed)
		}
		g, err := m.openGenerationRetryDatabase(openCtx, s, res, fallback, cached)
		if transientDatabaseOpen(err) {
			if fallbackGen != nil {
				return adoptFallback(false)
			}
			return nil, preparingOpen(err)
		}
		if err == nil {
			res = g.res
		}
		if err == nil && fallbackLanguage != "" && g.infoSnapshot().Estimated {
			m.dropGeneration(g)
			err = frontend.ErrTrackSourceUnavailable
		}
		if err == nil && s.offlineOriginal == nil && m.videoOff(s.caps) {
			if dec, needs := m.sourceNeedsVideoTranscode(ctx, g.infoSnapshot(), s.caps); needs {
				reason := core.ErrVideoTranscodingDisabled.Error()
				if dec.Reason != "" {
					reason += " (" + dec.Reason + ")"
				}
				m.log.Info("trying next candidate", "session", s.id, "release", res.Release.Name, "reason", reason)
				m.recordTimeline(s, TimelineEvent{
					Kind:    "candidate",
					Level:   "info",
					Message: "Skipped candidate " + releaseLabel(res.Release),
					Detail:  reason,
				})
				m.dropGeneration(g)
				lastErr = core.ErrVideoTranscodingDisabled
				if dec.Reason != "" {
					lastErr = fmt.Errorf("%w (%s)", lastErr, dec.Reason)
				}
				if pinned {
					lastErr = pinnedOpenError(res.Release, lastErr)
				}
				if s.exact || strictPin {
					return nil, lastErr
				}
				allUncached = false
				tried = append(tried, res.Release.ID)
				alternates = res.Alternates
				res, cached, fromResume = nil, nil, false
				continue
			}
		}
		if err == nil && fromResume && s.caps.Download && !s.exact && !rememberedInfoCodecCurrent(g.infoSnapshot(), s.caps) {
			m.dropGeneration(g)
			tried = append(tried, res.Release.ID)
			res, cached, fromResume = nil, nil, false
			continue
		}
		burned := false
		if err == nil {
			burned = m.knownHardSubbed(ctx, g)
		}
		if err == nil && !pinned && burned && m.hardSubtitleBlocked(ctx, res.Release) {
			m.dropGeneration(g)
			tried = append(tried, res.Release.ID)
			alternates = res.Alternates
			res, cached, fromResume = nil, nil, false
			continue
		}
		if err == nil && (auto || slotAudioFallback != "") && !pinned {
			info := g.infoSnapshot()
			required := probedRequiredAudioLanguage(profile, s.title, res.Release, info, fromResume)
			audioOK := slotAudioFallback != "" || m.probedAudioAcceptable(s, profile, info)
			if !audioOK && res.Release.ID == resumeRelease {
				audioOK = true
				if len(wanted) > 0 {
					m.selectAudioFallback(ctx, s, g, wanted[0])
				}
			}
			if !audioOK && m.hasAuthoritativeAutoChoice(s, res.Release.ID) && m.ownerPinAllows(s, res.Release.ID) && m.rememberedChoiceAllows(s, res.Release.ID) {
				audioOK = true
			}
			if !audioOK && required == "" && !burned && len(wanted) > 0 {
				if reuseAudioVerdict && searchScopeOK && !searchIncomplete && !evidence.transient.Load() && !evidence.coverage.Incomplete() {
					if m.audioFallbackCached(ctx, s.ident.key, s.profileKey, searchScope, res.Release.ID) {
						// A persisted lookup can block while another resolve updates the revision.
						if sc, ok := m.audioFallbackScope(s, wanted); ok && sc == searchScope {
							audioOK = true
							m.selectAudioFallback(ctx, s, g, wanted[0])
						}
					}
				} else if !checkedAudioPool && supportsAudioVerdicts && len(tried) == 0 &&
					s.offlineOriginal == nil && !s.isKind() && s.caps.BroadcastReadyRelease == "" {
					// Ask for the whole pool before excluding the prepared release.
					// Exclusion retries skip feed and vault discovery.
					if fallbackGen != nil {
						m.dropGeneration(fallbackGen)
					}
					fallbackGen, fallbackBurned, fallbackLanguage = g, false, wanted[0]
					res, cached, fromResume, alternates = nil, nil, false, nil
					attempt--
					continue
				}
			}
			if required != "" || !audioOK || len(audioRejected) != 0 {
				m.saveReleaseProbe(ctx, res.Release, res.NZB, info, true)
				if m.deps.OnVersionProbed != nil {
					m.deps.OnVersionProbed(s.ident.key, res.Release)
				}
			}
			if required != "" || burned || !audioOK {
				reason := "probed release lacks viewer audio language"
				lang := ""
				if required != "" {
					lang = required
					reason = fmt.Sprintf("audio is not in the profile's language (%s)", lang)
					lastErr = &core.RequiredAudioLanguageError{Language: releaseparse.LanguageDisplayName(lang)}
				} else if !audioOK && len(wanted) > 0 {
					lang = wanted[0]
				} else if burned {
					reason = "burned-in subtitles detected"
				}
				usable := !info.Estimated || lang == ""
				if usable && (fallbackGen == nil || fallbackBurned && !burned) {
					if fallbackGen != nil {
						m.dropGeneration(fallbackGen)
					}
					fallbackGen, fallbackBurned, fallbackLanguage = g, burned, lang
				} else {
					m.dropGeneration(g)
				}
				m.log.Info("trying next candidate", "session", s.id, "release", res.Release.Name, "reason", reason)
				m.recordTimeline(s, TimelineEvent{
					Kind:    "candidate",
					Level:   "info",
					Message: "Skipped candidate " + releaseLabel(res.Release),
					Detail:  reason,
				})
				allUncached = false
				if required != "" && needsAudioProbe && unknownAudioProbes < maxUnknownAudioProbes {
					attempt--
				}
				tried = append(tried, res.Release.ID)
				if lang != "" {
					audioRejected = append(audioRejected, res.Release)
					if audioSearch != nil && fallbackGen != nil {
						audioSearch.Start()
					}
				}
				alternates = res.Alternates
				res, cached, fromResume = nil, nil, false
				continue
			}
		}
		if err == nil {
			if slotAudioFallback != "" && matchingFallbackTrack(g.infoSnapshot(), "audio", []string{slotAudioFallback}) < 0 {
				m.selectAudioFallback(ctx, s, g, slotAudioFallback)
			}
			selected, admitErr := adoptInitial(g)
			if !errors.Is(admitErr, core.ErrStreamLimit) || (s.exact && slotAudioFallback == "") || strictPin || ctx.Err() != nil {
				return selected, admitErr
			}
			usenetLimitErr, searchIncomplete, allUncached = admitErr, true, false
			tried = append(tried, res.Release.ID)
			alternates = res.Alternates
			res, cached, fromResume = nil, nil, false
			continue
		}
		if ctx.Err() != nil {
			if !s.exact && errors.Is(ctx.Err(), context.DeadlineExceeded) && m.ctx.Err() == nil {
				m.log.Warn("release failed to open", "session", s.id, "release", res.Release.Name, "err", err)
				if fallbackGen != nil {
					return adoptFallback(false, res.Release.ID)
				}
				if g, aerr := adoptRuntimeFallback(res.Release.ID); g != nil || aerr != nil {
					return g, aerr
				}
				rt.commitPendingRejections(m.ctx, m, s)
			}
			return nil, ctx.Err()
		}
		if pinned {
			if !m.notePinnedFailure(ctx, s, res.Release, err) {
				m.notePreferredOpenFailure(ctx, s, res.PreferenceUsed, res.Release.ID, err)
			}
			err = pinnedOpenError(res.Release, err)
			if strictPin {
				return nil, err
			}
		}
		lastErr = err
		noteOpenCooldown(err)
		if !settledOpenFailure(err) {
			searchIncomplete = true
		}
		if s.offlineOriginal != nil && errors.Is(err, frontend.ErrVersionUnavailable) {
			if s.exact {
				return nil, err
			}
			allUncached = false
			tried = append(tried, res.Release.ID)
			alternates = res.Alternates
			res, cached, fromResume = nil, nil, false
			continue
		}
		// Bound release-level skips separately from actual playback failures.
		if errors.Is(err, core.ErrWrongContent) && wrongContentSkips < 8 {
			wrongContentSkips++
			attempt--
		}
		if s.exact && slotAudioFallback == "" && !s.offer.SameTier {
			if cooled := cooldown.Failure(); cooled != nil && openFailuresSettled {
				return nil, cooled
			}
			if errors.Is(err, frontend.ErrTrackSourceUnavailable) || errors.Is(err, core.ErrDownloadQueued) ||
				errors.Is(err, core.ErrPreparing) || errors.Is(err, core.ErrDownloadLimit) || errors.Is(err, core.ErrDownloadRefused) ||
				errors.Is(err, core.ErrReleaseIdentity) {
				return nil, err
			}
			if errors.Is(err, core.ErrNotFound) {
				return nil, fmt.Errorf("%w: %w", core.ErrNotAvailable, core.ErrSourceChanged)
			}
			if errors.Is(err, core.ErrNotCached) {
				return nil, s.pickedVersionUnavailable(err, true)
			}
			return nil, fmt.Errorf("%w: %w", core.ErrNotAvailable, s.pickedVersionUnavailable(err, false))
		}
		allUncached = allUncached && errors.Is(err, core.ErrNotCached)
		if core.SourceRetryAt(err).IsZero() {
			m.log.Warn("release failed to open", "session", s.id, "release", res.Release.Name, "err", err)
		}
		if core.SourceRetryAt(err).IsZero() && isSlot && !errors.Is(err, releasehealth.ErrBlocked) && !errors.Is(err, core.ErrVersionUnavailable) && !errors.Is(err, core.ErrReleaseIdentity) {
			m.noteStaleRelease(s.ident.key, res.Release.ID, s.title, "", err.Error())
		}
		if !pinned && core.SourceRetryAt(err).IsZero() {
			m.notePreferredOpenFailure(ctx, s, res.PreferenceUsed, res.Release.ID, err)
		}
		tried = append(tried, res.Release.ID)
		alternates = res.Alternates
		res, cached, fromResume = nil, nil, false
	}
	if ctx.Err() != nil {
		if !s.exact && errors.Is(ctx.Err(), context.DeadlineExceeded) && m.ctx.Err() == nil {
			if fallbackGen != nil {
				return adoptFallback(false)
			}
			if g, aerr := adoptRuntimeFallback(); g != nil || aerr != nil {
				return g, aerr
			}
			rt.commitPendingRejections(m.ctx, m, s)
		}
		return nil, ctx.Err()
	}
	if !errors.Is(ctx.Err(), context.Canceled) && m.ctx.Err() == nil {
		if fallbackGen != nil {
			// The loop ended on an attempt, probe or validation limit, not
			// on the candidates running out.
			return adoptFallback(false)
		}
		if g, aerr := adoptRuntimeFallback(); g != nil || aerr != nil {
			return g, aerr
		}
		rt.commitPendingRejections(m.ctx, m, s)
	}
	if s.offer.Release.ID != "" {
		return nil, s.offer.Unavailable()
	}
	if capFallbackAttempted && lastCapErr != nil {
		return nil, lastCapErr
	}
	if usenetLimitErr != nil {
		return nil, usenetLimitErr
	}
	return nil, releasesFailed(len(tried), lastErr, allUncached)
}

func (s *session) pickedVersionUnavailable(cause error, uncached bool) *core.PickedVersionError {
	err := &core.PickedVersionError{Uncached: uncached}
	if !uncached {
		err = s.offer.Unavailable()
	}
	if s.offer.ExactChoice {
		err.Cause = cause
	}
	return err
}

// searchEvidence carries facts about an audio-language search across its
// resolve attempts, which return only their last error.
type searchEvidence struct {
	transient atomic.Bool
	exhausted bool // only the most recent resolve can attest to exhaustion
	// coverage collects every indexer gap any resolve of this play noted: a
	// paused or silent indexer, a failed or skipped rescue, a failed search.
	coverage *core.SearchCoverage
}

type searchEvidenceKey struct{}

func withSearchEvidence(ctx context.Context, e *searchEvidence) context.Context {
	ctx, e.coverage = core.WithSearchCoverage(ctx)
	return context.WithValue(ctx, searchEvidenceKey{}, e)
}

// noteTransientSearch records that a candidate was lost to a failure that may
// clear on a replay, so the search did not see the whole set.
func noteTransientSearch(ctx context.Context) {
	if e, _ := ctx.Value(searchEvidenceKey{}).(*searchEvidence); e != nil {
		e.transient.Store(true)
	}
}

// resolveWithSearchEvidence keeps missing or incomplete resolver reports
// sticky across retries, including a successful retry after a source failure.
func resolveWithSearchEvidence(ctx context.Context, resolve func(context.Context) (*core.Resolution, error)) (*core.Resolution, error) {
	evidence, _ := ctx.Value(searchEvidenceKey{}).(*searchEvidence)
	if evidence == nil {
		return resolve(ctx)
	}
	result := core.CandidateSearchIncomplete
	ctx = core.WithCandidateSearchResult(ctx, func(report core.CandidateSearchResult) { result = report })
	res, err := resolve(ctx)
	evidence.exhausted = result == core.CandidateSearchExhausted && searchExhausted(err)
	if !evidence.exhausted && (result != core.CandidateSearchFound || err != nil || res == nil) {
		evidence.transient.Store(true)
	}
	return res, err
}

// searchExhausted reports whether a resolve error means the candidate set ran
// out, as opposed to a timeout, cancellation, uncached or auth failure that
// may clear on the next play.
func searchExhausted(err error) bool {
	return errors.Is(err, core.ErrNotAvailable) &&
		!errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) &&
		!errors.Is(err, core.ErrMoreCandidates) && !errors.Is(err, core.ErrNotCached) &&
		!errors.Is(err, core.ErrDebridAuth) && !errors.Is(err, core.ErrSourceUnavailable)
}

// settledOpenFailure reports whether a release failed to open for a reason
// that will not change on a replay (a transient error will).
func settledOpenFailure(err error) bool {
	return errors.Is(err, core.ErrArticleMissing) || errors.Is(err, core.ErrArticleCorrupt) ||
		errors.Is(err, core.ErrReleaseRejected) || errors.Is(err, core.ErrWrongContent) ||
		errors.Is(err, core.ErrVideoTranscodingDisabled) || errors.Is(err, core.ErrStereoRequiresVersion) || errors.Is(err, core.ErrStereoVideoEncode)
}

type otherCopiesTriedError struct{ error }

func (e otherCopiesTriedError) Unwrap() error          { return e.error }
func (e otherCopiesTriedError) OtherCopiesTried() bool { return true }

// releasesFailed is the error after every attempted release failed to open.
// It always wraps core.ErrNotAvailable and keeps the owner-facing cause
// classifiable: a debrid service rejecting its API key (a configuration
// problem) or every release uncached on the debrid accounts. Other release
// errors stay text only, so release-level sentinels (ErrNotFound and the
// like) cannot change how the failure is reported to the client.
func settledCooldownCandidate(err error) bool {
	return !core.SourceRetryAt(err).IsZero() || errors.Is(err, core.ErrReleaseRejected) ||
		errors.Is(err, core.ErrWrongContent) || errors.Is(err, core.ErrArticleMissing) || errors.Is(err, core.ErrArticleCorrupt)
}

func releasesFailed(n int, lastErr error, allUncached bool) error {
	var reqLang *core.RequiredAudioLanguageError
	switch {
	case errors.Is(lastErr, core.ErrPreparing):
		return lastErr
	case store.IsDatabaseWriteContention(lastErr):
		return fmt.Errorf("%w: %w", core.ErrPreparing, lastErr)
	case !core.SourceRetryAt(lastErr).IsZero():
		return fmt.Errorf("%d releases failed: %w", n, lastErr)
	case errors.Is(lastErr, core.ErrVideoTranscodingDisabled):
		return fmt.Errorf("%d releases failed: %w", n, lastErr)
	case errors.As(lastErr, &reqLang):
		return fmt.Errorf("%d releases failed: %w", n, lastErr)
	case errors.Is(lastErr, frontend.ErrTrackSourceUnavailable):
		return fmt.Errorf("%d releases failed: %w", n, lastErr)
	case errors.Is(lastErr, core.ErrDebridAuth):
		return fmt.Errorf("%w: %d releases failed (last: %v): %w", core.ErrNotAvailable, n, lastErr, core.ErrDebridAuth)
	case allUncached && n > 0:
		// Keep the typed last cause, including queued/refused/limit and
		// UncachedError's settings, for the protocol adapter to explain.
		return fmt.Errorf("%d releases failed: %w", n, lastErr)
	case errors.Is(lastErr, context.DeadlineExceeded):
		return fmt.Errorf("%w: %d releases failed (last: %v): %w", core.ErrNotAvailable, n, lastErr, context.DeadlineExceeded)
	case errors.Is(lastErr, core.ErrSourceUnavailable), errors.Is(lastErr, core.ErrArticleMissing), errors.Is(lastErr, core.ErrArticleCorrupt), errors.Is(lastErr, core.ErrReleaseRejected):
		return fmt.Errorf("%w: %d releases failed (last: %v): %w", core.ErrNotAvailable, n, lastErr, core.ErrSourceUnavailable)
	}
	return fmt.Errorf("%w: %d releases failed (last: %v)", core.ErrNotAvailable, n, lastErr)
}

// failoverBudget counts candidate starts on the failover's coordinating
// goroutine. A nil budget is unlimited.
type failoverBudget struct {
	remaining int
}

func (b *failoverBudget) available() bool {
	return b == nil || b.remaining > 0
}

func (b *failoverBudget) charge() {
	if b != nil {
		b.remaining--
	}
}

// nextResolution returns the next release to try: an untried alternate when
// NZBs can be fetched directly, else a fresh Resolve excluding tried ones.
func (m *Manager) nextResolution(ctx context.Context, s *session, tried []string, alternates []core.Release) (*core.Resolution, error) {
	return m.nextResolutionTracking(ctx, s, &tried, nil, alternates, searchAllAlternates)
}

type initialAlternateSearchKey struct{}

type alternateSearch uint8

const (
	searchAllAlternates alternateSearch = iota
	searchKnownAlternates
	searchStallRecovery
	searchSlowStartup
	searchAutoLanguageFallback
	searchReadAheadAlternate
)

// nextResolutionTracking returns the next release to try and appends any
// alternates whose FetchNZB fails into *tried so subsequent Resolve calls
// exclude them instead of retrying dead links.
func (m *Manager) nextResolutionTracking(ctx context.Context, s *session, tried *[]string, audioRejected []core.Release, alternates []core.Release, mode alternateSearch) (*core.Resolution, error) {
	return m.nextResolutionWithBudget(ctx, s, tried, audioRejected, alternates, mode, nil)
}

// nextResolutionWithBudget charges alternates before fetching them and
// resolver results when selected for opening. Resolver passes that only
// discover candidates do not spend a candidate attempt.
func (m *Manager) nextResolutionWithBudget(ctx context.Context, s *session, tried *[]string, audioRejected []core.Release, alternates []core.Release, mode alternateSearch, budget *failoverBudget) (*core.Resolution, error) {
	readAhead := mode == searchReadAheadAlternate
	knownOnly := mode == searchKnownAlternates || readAhead
	prefer, offer, exact := s.prefer, s.offer, s.exact
	if ownerReleaseSwitch(ctx) {
		prefer, offer, exact = "", core.VersionOffer{}, false
	}
	if mode == searchAutoLanguageFallback {
		// A language slot issued before discovery can fall back to Auto.
		// Its own alternates were ranked for the selected language.
		prefer, offer, exact = "", core.VersionOffer{}, false
		alternates = nil
	}
	ctx = core.WithPlaybackDelivery(core.WithPlaybackVersionOffer(ctx, prefer, offer))
	ctx = releasehealth.WithLookupBudget(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback))
	exclude := slices.Clone(*tried)
	if offer.SameTier {
		exclude = append(exclude, offer.Release.ID)
	}
	for _, id := range s.caps.BroadcastExclude {
		if !m.ownerChoiceCovers(s, id) {
			exclude = append(exclude, id)
		}
	}
	pref, _ := m.preferredRelease(s)
	if ownerReleaseSwitch(ctx) {
		pref = ""
	}
	strictPin := !m.ownerPinAllows(s, "")
	isSlot := core.IsExplicitVersionSlotSelector(prefer)
	m.mu.Lock()
	for id := range m.openFailures[s.ident.key] {
		if id != pref && !slices.Contains(exclude, id) {
			exclude = append(exclude, id)
		}
	}
	if !exact {
		for _, id := range m.staleReleasesLocked(s.ident.key, m.now()) {
			if id != pref && !slices.Contains(exclude, id) {
				exclude = append(exclude, id)
			}
		}
	}
	m.mu.Unlock()
	fetch := m.deps.FetchNZB
	if fetch == nil && knownOnly {
		fetch = func(ctx context.Context, r core.Release) ([]byte, error) {
			u := m.effectiveResolveUser(ctx, s.user)
			res, err := m.deps.Resolver.Resolve(core.WithCachedIndexerSearch(ctx), core.ResolveRequest{
				Title: s.title, Client: s.caps, User: &u, Prefer: r.ID, PreferredOnly: true,
			})
			if err != nil {
				return nil, err
			}
			if !res.MatchesVersion(r.ID) || len(res.NZB) == 0 {
				return nil, core.ErrNotAvailable
			}
			return res.NZB, nil
		}
	}
	var fetchCooldown core.EarliestSourceCooldown
	var deferredFetch error
	fetchesSettled := true
	if fetch != nil {
		cfg := m.config().Resolver
		usenetFirst := strings.EqualFold(strings.TrimSpace(cfg.SourcePreference), "usenet")
		altSel, altFallback, screen := s.alternateMeta()
		// Fetches run sequentially. A timed-out on-demand fetch has returned
		// and cancelled its request, so the next eligible source may open.
		var fetchErr error
		fetched := 0
		gate := m.failoverPreferenceGate(ctx, s, exclude)
		for i, alt := range alternates {
			// Let the resolver exhaust Usenet before using other sources.
			if usenetFirst && alt.Protocol != core.ProtocolUsenet &&
				(cfg.SourceAlwaysFirst || !knownOnly && !exact && isAutoVersionSelector(prefer)) {
				continue
			}
			if alt.ID == "" || !m.ownerPinAllows(s, alt.ID) || gate.blocks(alt.ID) || !m.channelSourceAllowed(s, alt) || m.titleReleaseRejected(ctx, s.ident.key, alt) || m.releaseNamesakeRejected(ctx, s, alt) || slices.Contains(exclude, alt.ID) || audioExcluded(audioRejected, alt) || !m.releaseMatchesTitle(ctx, alt, s.title) {
				continue
			}
			if !budget.available() || (budget == nil && !m.attemptAllowed(fetched)) {
				return nil, fetchErr
			}
			fetched++
			if !core.PlaybackAudioSearch(ctx).Admit() {
				return nil, core.ErrNotAvailable
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			budget.charge()
			fetchCtx := ctx
			cancelFetch := func() {}
			if ctx.Value(initialAlternateSearchKey{}) == true {
				fetchCtx, cancelFetch = coldAlternateFetchContext(ctx, s, alt, i+1 < len(alternates))
			}
			nzb, err := m.fetchAlternate(fetchCtx, alt, fetch)
			cancelFetch()
			if err != nil {
				if alt.OpensOnDemand() && (errors.Is(err, core.ErrPreparing) || errors.Is(err, context.Canceled)) {
					return nil, err
				}
				if store.IsDatabaseWriteContention(err) || errors.Is(err, core.ErrPreparing) && errors.Is(err, context.DeadlineExceeded) {
					deferredFetch = fmt.Errorf("%w: %w", core.ErrPreparing, err)
					fetchErr = deferredFetch
					fetchesSettled = false
					noteTransientSearch(ctx)
					continue
				}
				if ctx.Err() != nil {
					if errors.Is(ctx.Err(), context.DeadlineExceeded) && m.ctx.Err() == nil {
						if core.SourceRetryAt(err).IsZero() {
							m.log.Warn("alternate nzb fetch failed", "session", s.id, "release", alt.Name, "err", err)
						}
					}
					return nil, ctx.Err()
				}
				fetchCooldown.Add(err)
				fetchesSettled = fetchesSettled && settledCooldownCandidate(err)
				if !readAhead && core.SourceRetryAt(err).IsZero() {
					m.log.Warn("alternate nzb fetch failed", "session", s.id, "release", alt.Name, "err", err)
					m.recordTimeline(s, TimelineEvent{
						Kind:    "candidate",
						Level:   "warn",
						Failing: true,
						Message: "Candidate failed: " + releaseLabel(alt),
						Detail:  OwnerError(err),
					})
				}
				fetchErr = err
				if !settledOpenFailure(err) {
					// A later resolve may answer ErrNotAvailable and hide this.
					noteTransientSearch(ctx)
				}
				if !readAhead && isSlot && core.SourceRetryAt(err).IsZero() && !errors.Is(err, releasehealth.ErrBlocked) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, core.ErrDebridThrottled) {
					m.noteStaleRelease(s.ident.key, alt.ID, s.title, "", err.Error())
				}
				// A fresh Resolve must not retry a link that just failed.
				exclude = append(exclude, alt.ID)
				if !slices.Contains(*tried, alt.ID) {
					*tried = append(*tried, alt.ID)
				}
				continue
			}
			if !readAhead {
				m.recordTimeline(s, TimelineEvent{
					Kind:    "resolve",
					Level:   "info",
					Message: "Selected alternate " + releaseLabel(alt),
					Detail:  timelineCandidateDetail(alt, len(alternates)-i-1),
				})
			}
			return &core.Resolution{
				VersionSelector: altSel,
				QualityFallback: altFallback,
				Screen:          screen,
				Title:           s.ident.key,
				Release:         alt,
				HealthVerified:  len(verifiedAlternate(ctx, alt)) > 0,
				NZB:             nzb,
				Alternates:      slices.Clone(alternates[i+1:]),
				ResolvedAt:      m.now(),
			}, nil
		}
		if fetchErr != nil && (!budget.available() || (budget == nil && !m.attemptAllowed(fetched))) {
			return nil, fetchErr
		}
	}
	if deferredFetch != nil {
		return nil, deferredFetch
	}
	if knownOnly || (!strictPin && pref == "" && core.PlaybackAudioSearch(ctx).Exhausted()) {
		return nil, core.ErrNotAvailable
	}
	u := m.effectiveResolveUser(ctx, s.user)
	if !strictPin && pref == "" && s.caps.BroadcastReadyRelease != "" {
		ready, ok := m.deps.Resolver.(interface {
			ResolveReadyChannel(context.Context, core.ResolveRequest) (*core.Resolution, error)
		})
		if !ok {
			return nil, core.ErrNotAvailable
		}
		req := core.ResolveRequest{Title: s.title, Client: s.caps, User: &u, Exclude: exclude, ExcludeReleases: slices.Clone(audioRejected), Prefer: s.caps.BroadcastReadyRelease}
		if !exact && isAutoVersionSelector(prefer) {
			req.Prefer = ""
		}
		// A freshly verified source may already have its exact payload on
		// disk. Revalidate evidence, then avoid another indexer/provider grab.
		if evidence, ok := m.deps.Resolver.(interface {
			ReadyChannelRelease(context.Context, core.ResolveRequest) (core.Release, bool)
		}); ok && m.resume != nil {
			if r, live := evidence.ReadyChannelRelease(ctx, req); live && r.ID == req.Prefer {
				if rec, err := m.resume.get(ctx, u.ID, s.ident.key); err == nil && rec != nil && rec.releaseID == r.ID {
					if payload, err := m.resume.readResumeNZB(ctx, rec); err == nil {
						budget.charge()
						return &core.Resolution{Title: s.ident.key, Release: r, NZB: payload, ResolvedAt: m.now()}, nil
					}
				}
			}
		}
		res, err := ready.ResolveReadyChannel(ctx, req)
		if err == nil && res != nil {
			budget.charge()
		}
		return res, err
	}
	search := core.PlaybackAudioSearch(ctx)
	remaining := search.Remaining()
	req := core.ResolveRequest{
		Title:           s.title,
		Client:          s.caps,
		User:            &u,
		Exclude:         slices.Clone(exclude),
		ExcludeReleases: slices.Clone(audioRejected),
		Prefer:          prefer,
		// Disc admission already selected a concrete authored-disc offer.
		// Let the broker retry another disc when this one cannot be validated;
		// accepting the resolver's ordinary-video fallback would only fail the
		// exact-release fence as a misleading ErrSourceChanged.
		PreferredOnly: exact,
	}
	if _, recovering := ctx.Value(unreadableInputRecoveryKey{}).(releasepolicy.VersionFallback); recovering {
		req.PreferredOnly = false
		if !isSlot {
			req.Prefer = ""
		}
	}
	if (mode == searchStallRecovery || mode == searchSlowStartup) && offer.Release.ID == "" && prefer != core.MoreVersionsSelector {
		req.Prefer, req.PreferredOnly = "", false
	}
	if mode == searchStallRecovery && offer.Release.ID == "" {
		if g := s.current(); g != nil {
			if video := g.infoSnapshot().Video(); video != nil {
				switch core.ResolutionTier(video.Width, video.Height) {
				case 2160:
					req.RecoveryMaxHeight = 1080
				case 1080:
					req.RecoveryMaxHeight = 720
				}
			}
		}
	}
	res, err := resolveWithSearchEvidence(ctx, func(ctx context.Context) (*core.Resolution, error) {
		return m.deps.Resolver.Resolve(ctx, req)
	})
	if err != nil {
		if fetchesSettled && ctx.Err() == nil && (errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrNoSources)) {
			if paused := fetchCooldown.Failure(); paused != nil {
				return nil, paused
			}
		}
		return nil, err
	}
	if res == nil || res.Release.ID == "" || len(res.NZB) == 0 {
		return nil, fmt.Errorf("%w: resolver returned no usable release", core.ErrNotAvailable)
	}
	if id := res.PreferenceFailed; id != "" && !slices.Contains(exclude, id) {
		// The preferred release could not be used: later sequential and
		// raced attempts of this session must not return to it.
		*tried = append(*tried, id)
		m.noteStaleRelease(s.ident.key, id, s.title, res.Release.ID, "preferred release failed validation")
	}
	pinned := m.ownerChoiceCovers(s, res.Release.ID)
	if !pinned && (search.KnownWrong(res.Release) || (remaining == search.Remaining() && !search.Admit())) {
		return nil, core.ErrNotAvailable
	}
	if isSlot && len(res.FailedReleases) > 0 {
		for _, failedID := range res.FailedReleases {
			m.noteStaleRelease(s.ident.key, failedID, s.title, res.Release.ID, "failed validation during picked version failover")
		}
	}
	if !strictPin && slices.Contains(exclude, res.Release.ID) {
		return nil, fmt.Errorf("%w: resolver returned an excluded release", core.ErrNotAvailable)
	}
	m.recordTimeline(s, TimelineEvent{
		Kind:    "resolve",
		Level:   "info",
		Message: "Resolved " + releaseLabel(res.Release),
		Detail:  timelineCandidateDetail(res.Release, len(res.Alternates)),
	})
	budget.charge()
	return res, nil
}

func transientDatabaseOpen(err error) bool {
	if store.IsDatabaseWriteContention(err) || errors.Is(err, errPayloadFileBusy) {
		return true
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() error }:
		return transientDatabaseOpen(wrapped.Unwrap())
	case interface{ Unwrap() []error }:
		// These markers add context to the same failure. A separate cause
		// (for example an unreadable file) must still be handled normally.
		found := false
		for _, cause := range wrapped.Unwrap() {
			if cause == core.ErrPreparing || cause == errPayloadCommitUnknown {
				continue
			}
			if !transientDatabaseOpen(cause) {
				return false
			}
			found = true
		}
		return found
	default:
		return false
	}
}

func preparingOpen(err error) error {
	if errors.Is(err, core.ErrPreparing) {
		return err
	}
	return fmt.Errorf("%w: %w", core.ErrPreparing, err)
}

// Retry the same resolved payload once before handing a temporary refusal
// back to the caller. It never spends another candidate or searches again.
func (m *Manager) openGenerationRetryDatabase(ctx context.Context, s *session, res *core.Resolution, fallback func(int64) core.MediaInfo, cached ...*probeCache) (*generation, error) {
	g, err := m.openGeneration(ctx, s, res, fallback, cached...)
	if !transientDatabaseOpen(err) || ctx.Err() != nil {
		return g, err
	}
	timer := time.NewTimer(75 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, err
	case <-timer.C:
		return m.openGeneration(ctx, s, res, fallback, cached...)
	}
}

// openGeneration opens a release through the engine, exposes it on the
// loopback server and probes it. A release whose articles are missing is
// marked bad. When the probe fails for another reason, fallback supplies the
// media info.
func (m *Manager) openGeneration(ctx context.Context, s *session, res *core.Resolution, fallback func(size int64) core.MediaInfo, cached ...*probeCache) (*generation, error) {
	if s != nil && (s.user.ID != 0 || s.user.IsOwner || len(s.user.AllowedLibraries) > 0) {
		ctx = core.WithCatalogViewer(ctx, &s.user)
	}
	if !m.sourceAllowedByAlwaysUsenet(res.Release) {
		return nil, fmt.Errorf("%w: Always Usenet only uses Usenet", core.ErrNotAvailable)
	}
	if !m.ownerPinAllows(s, res.Release.ID) {
		return nil, fmt.Errorf("%w: owner pinned a different release", core.ErrNotAvailable)
	}
	pinned := m.ownerChoiceCovers(s, res.Release.ID)
	if pinned {
		ctx = core.WithOwnerPinnedRelease(ctx, res.Release.ID)
	}
	if !pinned && (slices.Contains(s.caps.BroadcastExclude, res.Release.ID) || !m.channelSourceAllowed(s, res.Release)) {
		return nil, fmt.Errorf("%w: source exceeds channel delivery budget", core.ErrNotAvailable)
	}
	if !pinned && m.titleReleaseRejected(ctx, s.ident.key, res.Release) {
		return nil, core.ErrReleaseRejected
	}
	// A cached local payload may contain the previous URL of a replaced
	// .strm file, or a pre-0.4 arrRef payload from a migrated resume row.
	// Refresh whenever the cached bytes are not a matching native local
	// payload for this exact release.
	if strings.HasPrefix(res.Release.GUID, "local-file:") && m.deps.FetchNZB != nil &&
		!localPayloadMatchesRelease(res.NZB, res.Release) {
		payload, err := m.deps.FetchNZB(ctx, res.Release)
		if err != nil {
			return nil, fmt.Errorf("refresh local file %s: %w", res.Release.Name, err)
		}
		if !bytes.Equal(payload, res.NZB) {
			fresh := *res
			fresh.NZB = payload
			res, cached = &fresh, nil
		}
	}
	// Recheck at the shared open boundary, including failover and old
	// cached alternates. A mismatch is request-specific, not a bad release.
	rel := res.Release
	staleOverride := rel.Target != nil && rel.Target.OwnerOverride && m.sourceOverrideID(s, s.caps, s.prefer) != rel.ID
	if staleOverride {
		return nil, fmt.Errorf("%w: release does not match requested source override", core.ErrReleaseIdentity)
	}
	if !pinned && (!m.releaseMatchesTitle(ctx, rel, s.title) || !payloadMatchesTitle(res.NZB, s.title)) {
		if s.title != nil && s.title.Type == core.TypeMovie {
			return nil, core.ErrReleaseIdentity
		}
		return nil, fmt.Errorf("%w: release does not match requested episode", core.ErrReleaseIdentity)
	}
	if sourced, ok := ctx.Value(prepareSourceReadyKey{}).(func()); ok {
		sourced()
	}
	_, canDeferHealth := m.deps.Resolver.(deferredPlaybackHealthChecker)
	deferHealth := canDeferHealth && res.DeferredPlaybackHealth && !res.HealthVerified && !pinned &&
		core.ExplicitPlay(ctx) && !core.IsBackgroundCheck(ctx) && !core.DiscNavigation(ctx)
	if verifier, ok := m.deps.Resolver.(interface {
		VerifyPlaybackResolution(context.Context, *core.Resolution) error
	}); ok && !deferHealth && res.StagedHealth == nil && !res.HealthVerified && !res.Release.GrantedLocalFile() && !res.Release.OpensOnDemand() {
		if err := verifier.VerifyPlaybackResolution(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), res); err != nil {
			if transientDatabaseOpen(err) {
				return nil, preparingOpen(err)
			}
			return nil, fmt.Errorf("check %s before playback: %w", res.Release.Name, err)
		}
		verified := *res
		verified.HealthVerified = true
		res = &verified
	}
	ctx = observeUsenetOpen(ctx)
	openStarted := time.Now()
	finishOpen := core.MeasureWait(ctx, "playback.open_source")
	openCtx := ctx
	if !pinned && !s.exact && res.Release.GrantedLocalFile() && bytes.HasPrefix(res.NZB, []byte("ETHER-LOCAL/1\n")) {
		var cancel context.CancelFunc
		openCtx, cancel = context.WithTimeout(ctx, core.LocalFileProbeTimeout(ctx))
		defer cancel()
	}
	src, finish, err := m.openSource(openCtx, s.sources, res)
	finishOpen()
	confirmWarm := len(cached) > 0 && cached[0] != nil && cached[0].confirmOpening &&
		cached[0].releaseID == res.Release.ID && cached[0].nzbHash == nzbHash(res.NZB)
	requireOpening := deferHealth || res.StagedHealth != nil
	if err == nil && (requireOpening || confirmWarm) && src.Size() > 0 {
		readErr := confirmPlaybackOpening(ctx, src)
		switch {
		case readErr == nil:
			m.log.Info("playback opening confirmed before full health check", "session", s.id, "release_ref", logredact.Fingerprint(res.Release.ID))
		case !requireOpening && errors.Is(readErr, core.ErrNotAvailable) && ctx.Err() == nil:
			// Play already owns an open source and a matching probe. A
			// pending optional prefetch (or a source without contextual
			// reads) cannot veto playback of that source.
		default:
			finish(src.Close())
			err = fmt.Errorf("read opening: %w", readErr)
		}
	}
	m.log.Debug("playback candidate open", "session", s.id, "release", res.Release.ID, "duration", time.Since(openStarted), "ok", err == nil)
	m.noteLiveOpen(ctx, s.id, res, time.Since(openStarted), err)
	if err != nil {
		if transientDatabaseOpen(err) {
			return nil, preparingOpen(err)
		}
		m.rememberOpenFailure(s, res.Release, err)
		if !pinned && permanentSourceFailure(err) {
			m.markBad(res.Release.ID, "invalid source on open")
		}
		openErr := fmt.Errorf("open %s: %w", res.Release.Name, err)
		if ctx.Err() == nil {
			m.recordTimeline(s, TimelineEvent{
				Kind:    "candidate",
				Level:   "warn",
				Failing: true,
				Message: "Candidate failed: " + releaseLabel(res.Release),
				Detail:  OwnerError(openErr),
			})
		}
		return nil, openErr
	}
	if src.Size() <= 0 {
		finish(src.Close())
		openErr := fmt.Errorf("open %s: empty media file", res.Release.Name)
		if ctx.Err() == nil {
			m.recordTimeline(s, TimelineEvent{
				Kind:    "candidate",
				Level:   "warn",
				Failing: true,
				Message: "Candidate failed: " + releaseLabel(res.Release),
				Detail:  OwnerError(openErr),
			})
		}
		return nil, openErr
	}
	g, err := m.probeGeneration(ctx, s, res, src, finish, fallback, cached...)
	if err == nil && g != nil {
		if err = m.stagedHealthGate(ctx, s, g); err != nil {
			m.dropGeneration(g)
			return nil, err
		}
	}
	if err == nil && g != nil && !pinned && s.caps.BroadcastBitrateKbps > 0 {
		// Resolve may only know a pack's size. Admit the selected file using
		// its actual byte size, never the aggregate pack or an unknown size.
		file := res.Release
		file.Size, file.Info.FullSeason = g.src.Size(), false
		file.Info.Stereo3D = releaseparse.StereoLayout(file, g.src.Name(), g.infoSnapshot())
		if video := g.infoSnapshot().Video(); video != nil {
			file.Info.Height = max(file.Info.Height, core.ResolutionTier(video.Width, video.Height))
		}
		if !m.channelSourceAllowed(s, file) {
			m.dropGeneration(g)
			budgetErr := fmt.Errorf("%w: selected file exceeds channel delivery budget", core.ErrNotAvailable)
			if ctx.Err() == nil {
				m.recordTimeline(s, TimelineEvent{
					Kind:    "candidate",
					Level:   "warn",
					Failing: true,
					Message: "Candidate failed: " + releaseLabel(res.Release),
					Detail:  OwnerError(budgetErr),
				})
			}
			return nil, budgetErr
		}
	}
	if transientDatabaseOpen(err) {
		return nil, preparingOpen(err)
	}
	if !errors.Is(err, errRuntimeMismatchDeferred) && !errors.Is(err, frontend.ErrVersionUnavailable) {
		m.rememberOpenFailure(s, res.Release, err)
	}
	if err != nil {
		if ctx.Err() == nil {
			m.recordTimeline(s, TimelineEvent{
				Kind:    "candidate",
				Level:   "warn",
				Failing: true,
				Message: "Candidate failed: " + releaseLabel(res.Release),
				Detail:  OwnerError(err),
			})
		}
		return nil, err
	}
	if g != nil {
		m.recordTimeline(s, TimelineEvent{
			Kind:    "candidate",
			Level:   "info",
			Message: "Opened candidate " + releaseLabel(res.Release),
			Detail:  timelineOpenedDetail(g.infoSnapshot(), res.Release, g.src.Size()),
		})
	}
	return g, nil
}

type deferredPlaybackHealthChecker interface {
	CheckDeferredPlaybackHealth(*core.Resolution)
}

func confirmPlaybackOpening(ctx context.Context, src core.MediaSource) error {
	// A one-byte Usenet read fetches and decodes the leading article. The
	// container probe and the first media request can reuse those bytes.
	inner, _ := unwrapShared(src)
	reader, ok := inner.(core.ContextReaderAt)
	if !ok {
		return core.ErrNotAvailable
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var first [1]byte
	n, err := reader.ReadAtContext(core.WithPlaybackProbe(ctx), first[:], 0)
	if err == nil && n != len(first) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (m *Manager) probeGeneration(ctx context.Context, s *session, res *core.Resolution, src core.MediaSource, finish func(error), fallback func(int64) core.MediaInfo, cached ...*probeCache) (*generation, error) {
	return m.probeGenerationFile(ctx, s, res, src, finish, fallback, 0, cached...)
}

// Bound same-NZB attempts independently of the outer release budget.
const maxRuntimeFileRetries = 3

func (m *Manager) probeGenerationFile(ctx context.Context, s *session, res *core.Resolution, src core.MediaSource, finish func(error), fallback func(int64) core.MediaInfo, fileRetry int, cached ...*probeCache) (*generation, error) {
	defer core.MeasureWait(ctx, "playback.probe")()
	inner, closeShared := unwrapShared(src)
	// Probes, revisions and optional source interfaces must see the backend,
	// not the refcount wrapper. Close stays on the wrapper.
	share := src
	src = inner
	pinned := m.ownerChoiceCovers(s, res.Release.ID)
	knownDisc := false
	if s.ident.discNavigation {
		if layout, ok := src.(interface {
			InspectDisc(context.Context) iso.Menus
		}); ok {
			knownDisc = layout.InspectDisc(ctx).Format != ""
		} else if layout, ok := src.(interface{ DiscMenus() iso.Menus }); ok {
			knownDisc = layout.DiscMenus().Format != ""
		}
	}
	if isNonAVDocumentSource(src) {
		if finish != nil {
			finish(core.ErrNoUsableFile)
		}
		if closeShared != nil {
			_ = closeShared()
		} else {
			_ = share.Close()
		}
		return nil, core.ErrNoUsableFile
	}
	openedRevision := core.SourceRevision(&core.PlaySession{Key: s.ident.key, Source: src})
	g := &generation{warmReads: new(core.WarmReadWindow), sess: s, n: s.nextGen(), token: randomID(16), src: src, share: share, sharedClose: closeShared, finishSource: finish, res: res, indexReady: make(chan struct{})}
	if len(cached) > 0 && cached[0] != nil && cached[0].warmReads != nil &&
		cached[0].releaseID == res.Release.ID && cached[0].info.Size == src.Size() &&
		(cached[0].nzbHash == "" || (len(res.NZB) > 0 && cached[0].nzbHash == nzbHash(res.NZB))) {
		g.prewarmReads = cached[0].warmReads
	}
	if used, _ := ctx.Value(usenetOpenKey{}).(*atomic.Bool); used != nil {
		g.usenetUsed.Store(used.Load())
	}
	g.ctx, g.cancel = context.WithCancel(m.ctx)
	if core.IsBackgroundAnalysis(ctx) {
		g.ctx = core.WithBackgroundAnalysis(g.ctx)
	}
	m.mu.Lock()
	m.tokens[s.id+"/"+g.token] = g
	m.mu.Unlock()

	ctx = core.WithUsenetRead(ctx, func(context.Context) error {
		g.usenetUsed.Store(true)
		return nil
	})
	probeStarted := time.Now()
	pctx, cancel := context.WithTimeout(ctx, m.opts.ProbeTimeout)
	var info *core.MediaInfo
	var perr error
	var facts *probeCache
	prober := "cache"
	if len(cached) > 0 && cached[0] != nil && cached[0].releaseID == res.Release.ID && cached[0].info.Size == src.Size() &&
		(cached[0].fileScope == "" || cached[0].fileScope == encodeFileScope(res.Release.SelectedFileScope())) && !cached[0].info.Estimated && !cached[0].info.StreamListIncomplete &&
		(s.caps.Protocol != "vela" || (cached[0].info.Duration > 0 && cached[0].info.HasPlayableMedia())) &&
		(cached[0].nzbHash == "" || (len(res.NZB) > 0 && cached[0].nzbHash == nzbHash(res.NZB))) {
		facts = cached[0]
		copy := facts.info
		info = &copy
	}
	if info == nil && s.ident.discNavigation && s.isKind() {
		if discInfo, ok := core.DiscProbe(ctx, src); ok && discInfo.Size == src.Size() {
			if clean, valid := persistedProbeFacts(discInfo); valid {
				facts = &probeCache{info: clean, points: indexPointsOf(discInfo.Keyframes), pointsSource: discInfo.KeyframesSource, needsAugment: true}
				info = &facts.info
				prober = "retained-disc"
			}
		}
	}
	if info == nil {
		info, prober, perr = m.probeMedia(pctx, g, src, false)
	}
	cancel()
	probeDuration := time.Since(probeStarted)
	m.noteLiveProbe(ctx, s.id, res, prober, perr == nil && info != nil, probeStarted, probeDuration)
	var mi core.MediaInfo
	switch {
	case g.sourceFailure() != nil || g.articleMissing.Load():
		failure := g.sourceFailure()
		if failure == nil {
			failure = errSourceBroken
		}
		m.dropGeneration(g)
		if !pinned && permanentSourceFailure(failure) {
			m.markBad(res.Release.ID, "invalid source while probing")
		}
		return nil, failure
	case transientDatabaseOpen(perr):
		m.dropGeneration(g)
		return nil, preparingOpen(perr)
	case ctx.Err() != nil:
		m.dropGeneration(g)
		return nil, ctx.Err()
	case errors.Is(perr, core.ErrSourceUnavailable) || (prober == "native" && permanentSourceFailure(perr)):
		// The native probe read the source directly, so the loopback
		// server never saw the failure.
		m.dropGeneration(g)
		if !pinned && permanentSourceFailure(perr) {
			m.markBad(res.Release.ID, "invalid source while probing")
		}
		return nil, perr
	case perr != nil || info == nil:
		m.log.Warn("probe failed; using estimated media info", "session", s.id, "release", res.Release.Name, "err", perr)
		mi = core.CloneMediaInfo(fallback(src.Size()))
		mi.Estimated = true
		mi.StreamListIncomplete = true
		// An estimated catalogue runtime is not a container duration. A
		// guessed end can make part of a longer release unseekable.
		mi.Duration = 0
		mi.DurationEstimated = false
	default:
		mi = core.CloneMediaInfo(*info)
	}
	stereo := releaseparse.StereoLayout(res.Release, src.Name(), mi)
	explicit := s.exact && res.Release.ID == s.prefer && !s.ident.automaticVersion && s.caps.BroadcastBitrateKbps == 0
	isStereo := releaseparse.IsStereo(stereo)
	autoStereo := releaseparse.AutoStereo(stereo, s.threeDMode, s.caps)
	if !isStereo && s.threeDMode == core.ThreeDRequire && !explicit && !pinned && !s.isKind() {
		m.dropGeneration(g)
		return nil, core.ErrThreeDRequired
	}
	if isStereo && !explicit && !pinned && !autoStereo {
		if fileRetry < maxRuntimeFileRetries && res.Release.Protocol == core.ProtocolUsenet {
			if selector, ok := src.(interface{ NZBWithoutStream([]byte) ([]byte, bool) }); ok {
				if payload, ok := selector.NZBWithoutStream(res.NZB); ok {
					next := *res
					next.NZB = payload
					nextSource, nextFinish, err := m.openSource(ctx, s.sources, &next)
					if err == nil || transientDatabaseOpen(err) {
						m.dropGeneration(g)
						if err != nil {
							return nil, preparingOpen(err)
						}
						return m.probeGenerationFile(ctx, s, &next, nextSource, nextFinish, fallback, fileRetry+1)
					}
				}
			}
		}
		m.dropGeneration(g)
		if !mi.Estimated && mi.Video() != nil && mi.Video().Stereo3D != "" {
			m.saveReleaseProbe(ctx, res.Release, res.NZB, mi, true)
		}
		return nil, core.ErrStereoRequiresVersion
	}

	if v := mi.Video(); v != nil && isStereo {
		v.Stereo3D = stereo
		if autoStereo && !explicit && !pinned {
			if _, needs := m.probedNeedsVideoTranscode(mi, s.caps); needs {
				m.dropGeneration(g)
				return nil, core.ErrStereoVideoEncode
			}
		}
	}

	// Vela publishes stable source track identities in its initial plan. A
	// failed/incomplete probe cannot supply those identities. Let the bounded
	// candidate loop try another release, without blacklisting this one.
	if s.caps.Protocol == "vela" && !knownDisc && (mi.Estimated || mi.Duration <= 0 || !mi.HasPlayableMedia() || len(mi.Streams) == 0) {
		m.log.Warn("source lacks verified playback facts", "session", s.id, "release", res.Release.Name, "sourceSize", src.Size(), "releaseSize", res.Release.Size, "duration", mi.Duration, "estimated", mi.Estimated, "probeError", perr)
		m.dropGeneration(g)
		if pinned && perr != nil {
			return nil, fmt.Errorf("could not read the media tracks: %w", perr)
		}
		return nil, fmt.Errorf("probe %s: %w", res.Release.Name, frontend.ErrTrackSourceUnavailable)
	}
	if s.offlineOriginal != nil && !s.offlineOriginal(mi) {
		m.dropGeneration(g)
		return nil, frontend.ErrVersionUnavailable
	}
	if s.offer.Release.ID != "" && (!s.versionFallback.Allows(res.Release, mi) ||
		(s.offer.SameTier && res.Release.ID == s.offer.Release.ID)) {
		m.dropGeneration(g)
		return nil, s.offer.Unavailable()
	}
	if version, recovering := ctx.Value(unreadableInputRecoveryKey{}).(releasepolicy.VersionFallback); recovering && !version.Allows(res.Release, mi) {
		m.dropGeneration(g)
		return nil, core.ErrVersionUnavailable
	}
	// Reused persisted probes pass through here too, including a remembered
	// playback_resume release played from zero with no requested offset.
	rt := runtimeTrackerFrom(ctx)
	effTitle := m.titleWithEffectiveRuntime(s.title)
	holdRuntimeFallback := false
	if !pinned && !mi.Estimated && !mi.DurationEstimated && mi.Duration > 0 && effTitle != nil && !knownDisc && !(s.ident.discNavigation && s.isKind()) {
		mismatch := releaseRuntimeMismatch(effTitle, res.Release, src.Name(), mi.Duration) ||
			(!res.Release.GrantedLocalFile() && m.namesakeRequest(ctx, effTitle) && effTitle.Type != core.TypeEpisode &&
				namesakeDurationMismatch(effTitle.Runtime, mi.Duration))
		if mismatch && fileRetry < maxRuntimeFileRetries && res.Release.Protocol == core.ProtocolUsenet {
			if selector, ok := src.(interface{ NZBWithoutStream([]byte) ([]byte, bool) }); ok {
				if payload, ok := selector.NZBWithoutStream(res.NZB); ok {
					next := *res
					next.NZB = payload
					m.log.Info("trying next file in NZB", "session", s.id, "release", res.Release.Name,
						"reason", "runtime doesn't match this title", "file", src.Name(), "file_size", src.Size(),
						"probed", mi.Duration, "catalogue", effTitle.Runtime)
					nextSource, nextFinish, err := m.openSource(ctx, s.sources, &next)
					if err == nil {
						m.dropGeneration(g)
						return m.probeGenerationFile(ctx, s, &next, nextSource, nextFinish, fallback, fileRetry+1)
					}
					if !errors.Is(err, stream.ErrNoPlayableFile) {
						m.dropGeneration(g)
						return nil, fmt.Errorf("open alternate file in %s: %w", res.Release.Name, err)
					}
				}
			}
		}

		tentative, _ := ctx.Value(tentativeStartupProbeKey{}).(bool)
		if tentative && mismatch {
			// This optional race already has a playable primary. A late
			// loser cannot add a held fallback or reject the title's cut.
			m.dropGeneration(g)
			return nil, fmt.Errorf("probe %s: %w: alternate runtime differs from this title", res.Release.Name, errRuntimeMismatchDeferred)
		}
		if !mismatch {
			if rt != nil && !tentative {
				rt.observeMatch(res.Release, mi.Duration)
			}
		} else if rt != nil {
			decision, consensusDur, disagree := rt.observeMismatch(res.Release, mi.Duration, runtimeConsensusEligible(effTitle, res.Release, src.Name(), mi.Duration))
			switch decision {
			case runtimeAcceptLive:
				m.recordConsensusRuntime(ctx, s.title, consensusDur)
				for _, r := range disagree {
					if err := m.rejectRuntimeRelease(ctx, s, r); err != nil {
						m.log.Debug("persist runtime rejection failed", "key", s.title.Key, "release", r.ID, "err", err)
					}
					m.rememberOpenFailure(s, r, core.ErrReleaseRejected)
					rt.rejected(r)
				}
				m.log.Info("probed runtime consensus overrides catalogue runtime",
					"session", s.id, "release", res.Release.Name, "consensus", consensusDur, "catalogue", effTitle.Runtime)
			case runtimeHoldFallback:
				holdRuntimeFallback = true
			case runtimeDefer:
				m.dropGeneration(g)
				m.log.Info("trying next candidate", "session", s.id, "release", res.Release.Name, "reason", "runtime doesn't match this title",
					"file", src.Name(), "file_size", src.Size(),
					"probed", mi.Duration, "catalogue", effTitle.Runtime)
				return nil, fmt.Errorf("probe %s: %w: runtime doesn't match this title", res.Release.Name, errRuntimeMismatchDeferred)
			default:
				m.dropGeneration(g)
				if err := m.rejectRuntimeRelease(ctx, s, res.Release); err != nil {
					return nil, fmt.Errorf("remember runtime rejection: %w", err)
				}
				m.log.Info("trying next candidate", "session", s.id, "release", res.Release.Name, "reason", "runtime doesn't match this title",
					"file", src.Name(), "file_size", src.Size(),
					"probed", mi.Duration, "catalogue", effTitle.Runtime)
				return nil, fmt.Errorf("probe %s: %w: runtime doesn't match this title", res.Release.Name, core.ErrReleaseRejected)
			}
		} else {
			m.dropGeneration(g)
			if err := m.rejectRuntimeRelease(ctx, s, res.Release); err != nil {
				return nil, fmt.Errorf("remember runtime rejection: %w", err)
			}
			m.log.Info("trying next candidate", "session", s.id, "release", res.Release.Name, "reason", "runtime doesn't match this title",
				"file", src.Name(), "file_size", src.Size(),
				"probed", mi.Duration, "catalogue", effTitle.Runtime)
			return nil, fmt.Errorf("probe %s: %w: runtime doesn't match this title", res.Release.Name, core.ErrReleaseRejected)
		}
	}
	if size := src.Size(); size > 0 {
		mi.FileSize = size
		// Keep the probe's size for release matching and version selection.
		if mi.Size <= 0 {
			mi.Size = size
		}
	}
	if mi.Container == "" {
		mi.Container = containerFromName(src.Name())
	}
	mi.PreferredAudioLanguage = s.profileAudioLanguage
	correctReversedSubtitleDispositions(mi.Streams)
	// A cached warm probe was already augmented when it was made; running
	// AugmentMedia again would put its cost back on the Play path. Facts
	// rebuilt from the persisted probe had their per-viewer sidecars
	// stripped before they reached disk, so they augment again.
	augmentStarted := time.Now()
	if s.offlineOriginal == nil && (facts == nil || facts.needsAugment) && m.deps.AugmentMedia != nil {
		m.deps.AugmentMedia(ctx, s.title, &s.user, res, src, &mi)
	}
	m.log.Debug("media preparation completed", "session", s.id, "release", res.Release.ID,
		"probe", probeDuration, "probeCached", facts != nil, "prober", prober, "estimated", mi.Estimated,
		"augment", time.Since(augmentStarted))
	var points []IndexPoint
	var pointsSource core.KeyframeIndexSource
	if facts != nil {
		points = facts.points
		pointsSource = facts.pointsSource
		if len(points) == 0 {
			points = indexPointsOf(facts.info.Keyframes)
			pointsSource = facts.info.KeyframesSource
		}
	} else if len(mi.Keyframes) > 0 {
		points = indexPointsOf(mi.Keyframes)
		pointsSource = mi.KeyframesSource
	}
	mi.Keyframes = keyframesOf(points)
	if len(mi.Keyframes) > 0 {
		mi.KeyframesSource = pointsSource
	} else {
		mi.KeyframesSource = ""
	}
	needIndex := len(points) == 0 && !mi.Estimated && mi.Duration > 0
	// A historical open observation is never fresh authorization. Validation
	// belongs to source opening/probing, outside manager/session locks; a path
	// replacement or unsupported identity leaves all source facts unknown.
	if openedRevision != core.SourceRevision(&core.PlaySession{Key: s.ident.key, Source: src}) {
		openedRevision = ""
	}
	observation := core.PlaybackSourceObservation{}
	if openedRevision != "" {
		observation.Revision, observation.ReleaseID = openedRevision, res.Release.ID
		if !mi.Estimated {
			if video := mi.Video(); video != nil {
				observation.VideoCodec, observation.Height = video.Codec, video.Height
				observation.HDR = observedHDR(*video)
			}
		}
	}
	// The loopback server may already hold g; publish under its lock.
	g.publishInfo(mi, observation, TimeMap{Size: src.Size(), Duration: mi.Duration, Points: points})
	// The running time turns the source's playback read-ahead from minutes
	// into bytes; it starts only once a reader actually plays.
	if ps, ok := src.(core.PlaybackDurationSetter); ok && mi.Duration > 0 {
		ps.SetPlaybackDuration(mi.Duration)
	}
	setPlaybackRate(src, mi, points)
	g.mu.Lock()
	g.needIndex = needIndex
	g.needTrackProbe = s.caps.Protocol == "plex" && mi.StreamListIncomplete && s.offlineOriginal == nil
	g.needTrailer = prober == "native" || (facts != nil && facts.needsAugment)
	g.mu.Unlock()
	if holdRuntimeFallback {
		if !rt.tryStashFallback(g, res, mi.Duration) {
			m.dropGeneration(g)
		}
		m.log.Info("trying next candidate", "session", s.id, "release", res.Release.Name, "reason", "runtime doesn't match this title",
			"file", src.Name(), "file_size", src.Size(),
			"probed", mi.Duration, "catalogue", effTitle.Runtime)
		return nil, fmt.Errorf("probe %s: %w: runtime doesn't match this title", res.Release.Name, errRuntimeMismatchDeferred)
	}
	if !generationFillsDeferred(ctx) {
		m.startGenerationFills(g.ctx, g)
	}
	return g, nil
}

// startGenerationFills starts the deferred keyframe-index and trailer fills
// once a probed generation has been chosen rather than set aside as a
// candidate-selection fallback.
func (m *Manager) startGenerationFills(ctx context.Context, g *generation) {
	if g == nil || ctx.Err() != nil {
		return
	}
	g.mu.Lock()
	needIndex, needTrailer, needTrackProbe := g.needIndex, g.needTrailer, g.needTrackProbe
	g.needIndex, g.needTrailer, g.needTrackProbe = false, false, false
	g.mu.Unlock()
	if !core.IsWarmExtras(ctx) && g.res != nil && g.res.DeferredPlaybackHealth && !g.res.HealthVerified {
		if checker, ok := m.deps.Resolver.(deferredPlaybackHealthChecker); ok {
			g.deferredHealth.Do(func() { checker.CheckDeferredPlaybackHealth(g.res) })
		}
	}
	if needIndex {
		// Play never waits for the container index: publish now and fill
		// TimeMap.Points / MediaInfo.Keyframes in the background.
		m.startIndexFill(ctx, g)
	} else {
		g.markIndexReady()
	}
	if needTrackProbe {
		m.startTrackProbe(ctx, g)
	}
	if needTrailer {
		// Persisted facts predate any tail fill; it only fills facts
		// that are still unknown, so a running decision never changes.
		m.startTrailerFill(ctx, g)
	}
}

// probeMedia reads stream parameters from the container headers when the
// native prober can vouch for them, and otherwise runs ffprobe through the
// loopback URL. A native probe costs no process and, for a validated Usenet
// source, usually no network read: the first article is already cached.
func (m *Manager) probeMedia(ctx context.Context, g *generation, src core.MediaSource, background bool) (*core.MediaInfo, string, error) {
	ctx = core.WithPlaybackProbe(ctx)
	authoredDuration := time.Duration(0)
	if authored, ok := src.(interface{ AuthoredDuration() time.Duration }); ok {
		authoredDuration = authored.AuthoredDuration()
	}
	applyAuthoredDuration := func(info *core.MediaInfo) *core.MediaInfo {
		if info != nil && authoredDuration > 0 {
			info.Duration = authoredDuration
			info.DurationEstimated = false
			if info.Size <= 0 {
				info.Size = src.Size()
			}
			if info.BitrateKbps <= 0 && info.Size > 0 {
				info.BitrateKbps = int(info.Size * 8 / authoredDuration.Milliseconds())
			}
		}
		return info
	}
	if core.IsWarmExtras(ctx) {
		src = warmFillSource(ctx, g)
	}
	addon := g.res != nil && g.res.Release.IsAddonHTTPStream()
	debridMKV := false
	if g.res != nil && g.res.Release.Protocol == core.ProtocolTorrent && debrid.IsPayload(g.res.NZB) &&
		m.deps.NativeTrailer != nil && !core.IsBackgroundAnalysis(ctx) {
		name := strings.ToLower(src.Name())
		debridMKV = strings.HasSuffix(name, ".mkv") || strings.HasSuffix(name, ".webm")
	}
	if addon || debridMKV {
		// Publish duration and tracks before optional trailer statistics. The
		// adopted generation still loads its seek index and trailer facts.
		started := time.Now()
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		info, err := transcode.ProbeHeader(core.WithReadOrigin(probeCtx, "playback.probe", "container headers"), src, src.Size(), transcode.DefaultHeaderProbeBudget)
		cancel()
		m.log.DebugContext(ctx, "playback header probe", "release", g.releaseID(), "took", time.Since(started), "ok", err == nil)
		if err == nil && (addon || info != nil && info.Duration > 0) {
			if m.opts.VerifyNativeProbe && g.res != nil && info != nil {
				m.startProbeVerify(g.sess.sources, g.res, *info)
			}
			return applyAuthoredDuration(info), "native", nil
		}
		if ctx.Err() != nil || permanentSourceFailure(err) || errors.Is(err, core.ErrSourceUnavailable) {
			return nil, "native", err
		}
	}
	if m.deps.NativeProbe != nil {
		started := time.Now()
		info, err := m.deps.NativeProbe(core.WithReadOrigin(ctx, "playback.probe", "container facts"), src)
		if err == nil && info != nil {
			if m.opts.VerifyNativeProbe && g.res != nil {
				m.startProbeVerify(g.sess.sources, g.res, *info)
			}
			return applyAuthoredDuration(info), "native", nil
		}
		if ctx.Err() != nil || permanentSourceFailure(err) || errors.Is(err, core.ErrSourceUnavailable) {
			return nil, "native", err
		}
		m.log.Debug("native probe deferred to ffprobe", "release", g.releaseID(), "took", time.Since(started), "err", err)
	}
	input := m.urlFor(g) + "?probe=1"
	if background {
		input += "&background=1"
	}
	var trackCtx context.Context
	var tracks <-chan []core.StreamInfo
	if m.deps.ReadMatroskaTracks != nil && !core.IsBackgroundFileProbe(ctx) && !core.IsWarmExtras(ctx) {
		var cancelTracks context.CancelFunc
		trackCtx, cancelTracks = context.WithCancel(ctx)
		defer cancelTracks()
		switch containerFromName(src.Name()) {
		case "mkv", "webm", "":
			tracks = m.startMatroskaTrackRead(trackCtx, g, src)
		}
	}
	info, err := m.deps.Transcoder.Probe(ctx, input)
	info = applyAuthoredDuration(info)
	if err == nil && m.deps.ReadMatroskaTracks != nil && transcode.NeedsMatroskaSubtitleTracks(info) {
		if tracks == nil && trackCtx != nil {
			// FFprobe may identify a Matroska file with a different extension.
			tracks = m.startMatroskaTrackRead(trackCtx, g, src)
		}
		transcode.CompleteMatroskaSubtitleTracks(info, awaitMatroskaTracks(ctx, tracks))
	}
	return info, "ffprobe", err
}

// startTrailerFill reads Matroska facts kept after the media (tail
// chapters, per-track statistics) off the Play path and merges only
// facts that were unknown, so a running decision never changes.
func (m *Manager) startTrailerFill(parent context.Context, g *generation) {
	if parent.Err() != nil || core.IsBackgroundAnalysis(parent) {
		return
	}
	if m.deps.NativeTrailer == nil || !g.acquire() {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		g.release()
		return
	}
	g.fills.Add(1)
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		// Release can block in a backend Close. Leave the manager wait group
		// first so shutdown is not pinned behind that Close.
		defer g.release()
		defer m.wg.Done()
		defer g.fills.Done()
		// The trailer usually sits next to the Cues the index fill reads;
		// waiting lets it share that fetch instead of competing with it.
		select {
		case <-g.indexReady:
		case <-parent.Done():
			return
		}
		ctx, cancel := context.WithTimeout(parent, m.opts.IndexTimeout)
		defer cancel()
		if ctx.Err() != nil {
			return
		}
		info := g.infoSnapshot()
		readCtx := core.WithReadOrigin(ctx, "playback.trailer", "container facts")
		if !m.deps.NativeTrailer(readCtx, warmFillSource(readCtx, g), &info) || ctx.Err() != nil {
			return
		}
		g.mu.Lock()
		chapterRead := info.ChaptersProbed && !g.info.ChaptersProbed
		if chapterRead {
			g.info.Chapters = slices.Clone(info.Chapters)
			g.info.ChaptersProbed = true
		}
		bitrateRead := false
		streams := slices.Clone(g.info.Streams)
		for i := range streams {
			if streams[i].BitrateKbps == 0 && i < len(info.Streams) && info.Streams[i].Index == streams[i].Index && info.Streams[i].BitrateKbps > 0 {
				streams[i].BitrateKbps = info.Streams[i].BitrateKbps
				bitrateRead = true
			}
		}
		g.info.Streams = streams
		updated := core.CloneMediaInfo(g.info)
		g.mu.Unlock()
		if (chapterRead || bitrateRead || len(updated.Chapters) > 0) && g.res != nil {
			m.persistReleaseProbe(ctx, g.res.Release, g.res.NZB, updated)
			if g.res.Title.IsPluginKey() {
				m.persistItemProbe(ctx, g.res.Title, updated)
			}
		}
	}()
}

// ProbeChapters resolves deferred chapter metadata for a client that is
// asking for the chapter timeline now. Ordinary Play never waits for it.
func (m *Manager) ProbeChapters(ctx context.Context, id, expectedRevision string) ([]core.Chapter, bool) {
	s := m.lookup(id)
	if s == nil || m.deps.NativeTrailer == nil {
		return nil, false
	}
	g := s.current()
	if g == nil || g.src == nil || !g.acquire() {
		return nil, false
	}
	defer g.release()
	if expectedRevision == "" || core.SourceRevision(&core.PlaySession{Key: s.ident.key, Source: g.src}) != expectedRevision {
		return nil, false
	}
	info := g.infoSnapshot()
	if !info.ChaptersProbed && info.Container == "mkv" && !info.Estimated {
		readCtx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
		m.deps.NativeTrailer(core.WithReadOrigin(readCtx, "playback.trailer", "requested chapters"), g.src, &info)
		cancel()
	}
	g.mu.Lock()
	updated := info.ChaptersProbed && !g.info.ChaptersProbed
	if updated {
		g.info.Chapters, g.info.ChaptersProbed = slices.Clone(info.Chapters), true
	}
	ch := slices.Clone(g.info.Chapters)
	probed := g.info.ChaptersProbed
	g.mu.Unlock()
	if s.current() != g || !probed {
		return nil, false
	}
	if updated && g.res != nil {
		m.noteReleaseProbeMemory(g.res.Release, g.res.NZB, info)
	}
	return ch, true
}

// startProbeVerify runs ffprobe after a native probe and logs any
// decision-relevant disagreement. It is a soak-test aid, off by default.
// The check opens its own source and serves it on a private loopback
// listener, because the generation that was probed may be retired (a
// decision-only session) long before ffprobe finishes.
func (m *Manager) startProbeVerify(sources *sourceLifetime, res *core.Resolution, native core.MediaInfo) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(m.ctx, 2*m.opts.ProbeTimeout)
		defer cancel()
		src, finish, err := m.openSource(ctx, sources, res)
		if err != nil {
			return
		}
		inner, closeShared := unwrapShared(src)
		verification := &generation{src: inner, sharedClose: closeShared, finishSource: finish}
		defer verification.retire()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !verification.acquire() {
				http.Error(w, "gone", http.StatusGone)
				return
			}
			defer verification.release()
			http.ServeContent(w, r, src.Name(), time.Time{}, io.NewSectionReader(src, 0, src.Size()))
		})}
		go srv.Serve(ln)
		defer srv.Close()
		ref, err := m.deps.Transcoder.Probe(ctx, "http://"+ln.Addr().String()+"/media")
		if err != nil || ref == nil {
			m.log.Debug("native probe verification skipped", "release", res.Release.Name, "err", err)
			return
		}
		if diff := probeDifference(native, *ref); diff != "" {
			m.log.Warn("native probe disagrees with ffprobe", "release", res.Release.Name, "diff", diff)
			return
		}
		m.log.Info("native probe verified", "release", res.Release.Name, "streams", len(native.Streams))
	}()
}

// probeDifference compares the facts playback decisions use.
func probeDifference(native, ref core.MediaInfo) string {
	var diffs []string
	add := func(format string, args ...any) { diffs = append(diffs, fmt.Sprintf(format, args...)) }
	if d := native.Duration - ref.Duration; d > time.Second || d < -time.Second {
		add("duration %v/%v", native.Duration, ref.Duration)
	}
	if len(native.Streams) != len(ref.Streams) {
		add("streams %d/%d", len(native.Streams), len(ref.Streams))
		return strings.Join(diffs, "; ")
	}
	for i, n := range native.Streams {
		r := ref.Streams[i]
		if r.ColorTransfer == "unknown" {
			r.ColorTransfer = ""
		}
		if n.Index != r.Index || n.Type != r.Type || n.Codec != r.Codec || n.Language != r.Language || n.Default != r.Default || n.Forced != r.Forced {
			add("stream %d identity %d/%s/%s/%s vs %d/%s/%s/%s", i, n.Index, n.Type, n.Codec, n.Language, r.Index, r.Type, r.Codec, r.Language)
		}
		switch n.Type {
		case "video":
			if !strings.EqualFold(n.Profile, r.Profile) || n.Level != r.Level || n.Width != r.Width || n.Height != r.Height || n.BitDepth != r.BitDepth ||
				n.ColorTransfer != r.ColorTransfer || n.DolbyVision != r.DolbyVision || n.DolbyVisionProfile != r.DolbyVisionProfile ||
				n.DolbyVisionCompatibilityID != r.DolbyVisionCompatibilityID || n.CodecString != r.CodecString {
				add("video %+v vs %+v", n, r)
			}
		case "audio":
			if n.Channels != r.Channels || n.SampleRate != r.SampleRate || (n.Profile != "" && !strings.EqualFold(n.Profile, r.Profile)) {
				add("audio %d %s %dch %dHz vs %s %dch %dHz", n.Index, n.Profile, n.Channels, n.SampleRate, r.Profile, r.Channels, r.SampleRate)
			}
		}
	}
	return strings.Join(diffs, "; ")
}

// startIndexFill reads the container keyframe index off the critical path
// and installs it on the generation (and the session's virtual map when
// this generation defines it) once read.
func (m *Manager) startIndexFill(parent context.Context, g *generation) {
	if parent.Err() != nil || core.IsBackgroundAnalysis(parent) {
		g.markIndexReady()
		return
	}
	if !g.acquire() {
		g.markIndexReady()
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		g.release()
		g.markIndexReady()
		return
	}
	g.fills.Add(1)
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		// Release can block in a backend Close. Leave the manager wait group
		// first so shutdown is not pinned behind that Close.
		defer g.release()
		defer m.wg.Done()
		defer g.fills.Done()
		defer g.markIndexReady()
		ctx, cancel := context.WithTimeout(parent, m.opts.IndexTimeout)
		defer cancel()
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		points, source, err := containerIndexWithSourceErr(core.WithReadOrigin(ctx, "playback.index", "container keyframes"), warmFillSource(ctx, g), g.src.Size())
		indexTime := time.Since(started)
		if ctx.Err() != nil {
			return
		}
		if len(points) == 0 {
			m.log.Debug("container keyframe index unavailable", "session", g.sess.id, "release", g.releaseID(), "size", g.src.Size(), "index_ms", indexTime.Milliseconds(), "err", err)
			return
		}
		m.log.Debug("container keyframe index loaded", "session", g.sess.id, "release", g.releaseID(), "keyframes", len(points), "source", source, "index_ms", indexTime.Milliseconds())
		g.setIndex(points, source)
		setPlaybackRate(g.src, g.infoSnapshot(), points)
		s := g.sess
		// Seeking uses the index at once; persisting it for later resumes
		// can take seconds (or wait out a database outage).
		s.mu.Lock()
		if s.virtualGen == g {
			s.virtual.Points = points
		}
		s.mu.Unlock()
		g.markIndexReady()
		if m.resume != nil && g.res != nil && len(g.res.NZB) > 0 {
			m.resume.noteLiveIndex(s.ident.userID, s.ident.key, g.res.Release, g.res.NZB, g.src.Size(), points, source)
			saveParent := m.ctx
			if core.IsWarmExtras(parent) {
				saveParent = parent
			}
			g.resumeWriteMu.Lock()
			ctx, cancel := context.WithTimeout(saveParent, 5*time.Second)
			err := m.resume.saveIndexForFile(ctx, s.ident.userID, s.ident.key, g.res.Release, g.res.NZB, g.src.Size(), keyframesOf(points), source)
			cancel()
			g.resumeWriteMu.Unlock()
			if err != nil {
				if store.IsUnavailable(err) {
					// Only an optimisation for later resumes; the stream
					// itself never needs it.
					m.log.Debug("save resume keyframe index skipped: database unreachable", "key", s.ident.key, "err", err)
				} else {
					m.log.Warn("save resume keyframe index failed", "key", s.ident.key, "err", err)
				}
			}
		}
	}()
}

// dropGeneration discards a generation that never became current.
func (m *Manager) dropGeneration(g *generation) {
	m.mu.Lock()
	delete(m.tokens, g.sess.id+"/"+g.token)
	m.mu.Unlock()
	g.markIndexReady()
	g.retire()
}

// forgetUnreadable marks a provably unreadable release bad, so neither the
// resolver, a remembered resume nor another candidate pass of this title
// picks it again.
func (m *Manager) forgetUnreadable(s *session, g *generation, reason string) {
	if g == nil || g.res == nil || g.releaseID() == "" || s.isKind() || !g.badReadMarked.CompareAndSwap(false, true) {
		return
	}
	if m.ownerChoiceCovers(s, g.releaseID()) {
		cause := g.sourceFailure()
		if cause == nil {
			cause = errors.New(reason)
		}
		m.notePinnedFailure(m.ctx, s, g.res.Release, cause)
		return
	}
	m.rememberOpenFailure(s, g.res.Release, g.sourceFailure())
	m.markBad(g.releaseID(), reason)
}

func (m *Manager) markBad(releaseID, reason string) {
	if m.deps.Resolver == nil {
		return
	}
	ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
	defer cancel()
	if err := m.deps.Resolver.MarkBad(ctx, releaseID, reason); err != nil {
		m.log.Warn("mark release bad failed", "release", releaseID, "err", err)
	}
}

// Failover swaps the session to the next candidate release, keeping the
// timestamp at. The current release is marked bad. When an HLS session
// reads from this playback session it is restarted on the new input at the
// same position. Returns the updated session.
func (m *Manager) Failover(ctx context.Context, sessionID string, at time.Duration) (*core.PlaySession, error) {
	s := m.lookup(sessionID)
	if s == nil {
		return nil, fmt.Errorf("playback: session %s: %w", sessionID, core.ErrNotFound)
	}
	if _, err := m.failover(ctx, s, s.current(), at, "failover requested"); err != nil && !errors.Is(err, errRequireRemux) {
		return nil, err
	}
	return s.snapshot(m.now()), nil
}

// FailoverInput handles an exhausted encoder input. The input URL identifies
// the exact source generation, so an old encoder's delayed exit cannot discard
// a newer source. Exhausted recovery closes the session and its resources.
func (m *Manager) FailoverInput(ctx context.Context, sessionID, inputURL string, at time.Duration) error {
	s := m.lookup(sessionID)
	if s == nil {
		return nil // the client already stopped
	}
	g := s.current()
	if g == nil || m.urlFor(g) != inputURL {
		return nil // another reader already recovered this input
	}
	_, err := m.failoverWith(ctx, s, g, at, failoverOpts{reason: "encoder input failed", stopOnFailure: true, inputFailure: true})
	return err
}

// failoverOpts controls candidate selection and recovery behavior. Permanent
// source failures are marked bad independently of these options.
type failoverOpts struct {
	ownerBlocked   bool
	encoder        bool        // encoder shortage: only accept a video-copy candidate
	stillNeeded    func() bool // speculative recovery rechecks before publishing a swap
	quietFailure   bool
	preserveBuffer bool
	reason         string
	down           bool
	repeatedStalls bool
	sourceBps      float64 // sustainable throughput of the current source
	sourceMeasured bool
	sourceStarved  bool // sustained slow delivery with no buffered media
	startup        bool
	stopOnFailure  bool
	inputFailure   bool // recovery of an encoder input, by the reader or the encoder
	missingArticle bool // a direct read reached a confirmed gap
	repairDeadline bool // repair forecast predicts a gap the viewer will reach
	strictDirect   bool // a different release needs a new direct-play decision
	// stallRecovery: the trigger is a stalled media host, not bad data.
	// When every alternate fails fast, the session may continue its
	// original release once instead of handing off over the same edge.
	stallRecovery bool
	// followPlayer: at was mapped from a failed source read, which may be
	// a container tail/index read or predate a seek; resume at the
	// player's latest segment request when the HLS session reports it.
	followPlayer bool
}

func (m *Manager) failover(ctx context.Context, s *session, observed *generation, at time.Duration, reason string) (*generation, error) {
	return m.failoverWith(ctx, s, observed, at, failoverOpts{reason: reason})
}

// maxStallContinues bounds how often a session may continue its release past
// a failover where every alternate failed fast. Bounded, so a genuinely dead
// release still ends or restarts within a few grace windows (issue #169).
const maxStallContinues = 1

// takeStallContinue consumes the session's grace to keep the current release
// through a media-host stall. Bad data and provider pauses (sources that
// refuse a range retry) cannot improve by waiting the same host out.
func (s *session) takeStallContinue(cur *generation) bool {
	if permanentSourceFailure(cur.sourceFailure()) {
		return false
	}
	if retry, ok := cur.src.(core.DirectPlayRetrier); ok && !retry.RetryDirectPlay() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stallContinues >= maxStallContinues {
		return false
	}
	s.stallContinues++
	return true
}

// failoverWith replaces generation observed. Concurrent callers that
// observed the same failing generation share one swap: the first does the
// work and the others return the generation it installed.
func (m *Manager) failoverWith(ctx context.Context, s *session, observed *generation, at time.Duration, fo failoverOpts) (result *generation, retErr error) {
	ctx, cancel := context.WithCancel(releasehealth.WithPlayback(ctx))
	defer cancel()
	if s.stopCtx != nil {
		stop := context.AfterFunc(s.stopCtx, cancel)
		defer stop()
		if s.stopCtx.Err() != nil {
			return nil, s.stopCtx.Err()
		}
	}
	if err := lock(ctx, s.failSem); err != nil {
		return nil, err
	}
	s.failingOver.Store(true)
	defer func() {
		s.failingOver.Store(false)
		unlock(s.failSem)
	}()
	// lock's select is random when the semaphore frees as ctx is cancelled
	// (a stopped Live TV session): a cancelled caller opens no provider.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	started := time.Now()

	s.mu.Lock()
	cur, closed, failovers := s.cur, s.closed, s.failovers
	ctx = core.WithOnDemandPlay(ctx, s.addonPlay)
	// A release that is provably unreadable (corrupt or missing data) can
	// never deliver this session, wherever its selection came from.
	var sourceErr error
	if cur == observed && cur != nil {
		sourceErr = cur.sourceFailure()
	}
	unreadable := !fo.encoder && permanentSourceFailure(sourceErr)
	// Initial segments can be produced without the viewer getting a
	// picture. For clients without timeline telemetry, use server output
	// as the available indication that playback has started.
	if fo.ownerBlocked && !closed && cur == observed && (s.sourcePins > 0 || s.originalRevision != "" || s.isKind()) {
		s.mu.Unlock()
		return cur, nil
	}
	beforePicture := s.exp.pictureAt.IsZero() && (!s.caps.NoPlaybackTelemetry || !s.startupReady)
	if !fo.startup && !beforePicture {
		ctx = core.WithDebridActiveRecovery(ctx)
	}
	replaceable := fo.ownerBlocked || s.replaceableLocked(unreadable || fo.repeatedStalls || fo.startup || (fo.sourceStarved && beforePicture))
	picked := s.binding == core.SourceBindingExplicit
	canSwapPick := picked && s.sourcePins == 0 && s.originalRevision == "" && !s.isKind()
	// Keep the existing candidate order and parallel search for transport
	// streams. Publication applies the same restart requirement to every file.
	direct := fo.strictDirect || (s.decision == core.DecisionDirectPlay && !isTransportStream(s.container, s.name))
	s.mu.Unlock()
	if closed {
		return nil, fmt.Errorf("playback: session %s ended: %w", s.id, core.ErrNotFound)
	}
	if cur != observed && !fo.startup {
		return cur, nil // someone else already swapped
	}
	if fo.startup && m.startupHasOutput(s) {
		return cur, nil
	}
	if fo.stillNeeded != nil && !fo.stillNeeded() {
		return cur, nil
	}
	if fo.ownerBlocked {
		if direct && !s.canRestartDirectPlay() {
			if hls, ok := m.deps.HLSLookup(s.id); !ok || hls == nil {
				return cur, nil
			}
			direct = false
		}
		ctx = context.WithValue(ctx, ownerReleaseSwitchKey{}, true)
	}
	if fo.down && !fo.startup && direct && !s.canRestartDirectPlay() {
		m.noteFailedDownFailover(s, nil)
		s.resetSpeed(m.now(), m.opts.SpeedGrace)
		return cur, nil
	}
	if picked && fo.sourceStarved && beforePicture {
		m.failStarvedStartup(s, cur, errChosenSourceTooSlow)
		return nil, errChosenSourceTooSlow
	}
	pinned := cur != nil && m.ownerChoiceCovers(s, cur.releaseID())
	strictPin := pinned && !m.ownerPinAllows(s, "")
	deadInput := unreadable && fo.inputFailure
	if deadInput {
		fo.stopOnFailure = true
	}
	if fo.stopOnFailure {
		defer func() {
			if fo.stopOnFailure && retErr != nil && !errors.Is(retErr, errRequireRemux) {
				if deadInput && s.stopCtx.Err() == nil {
					if pinned {
						retErr = pinnedOpenError(cur.res.Release, sourceErr)
					} else {
						retErr = fmt.Errorf("release %s: %w", cur.releaseID(), core.ErrVersionUnreadable)
					}
					m.emitEvent("error", s, retErr)
				}
				if fo.startup {
					m.failStarvedStartup(s, cur, errStartupSourceUnavailable)
				} else {
					m.Stop(s.id)
				}
			}
		}()
	}
	// Record bad data even when policy or the failover limit prevents a swap.
	if unreadable {
		m.forgetUnreadable(s, cur, fo.reason)
	}
	if strictPin {
		if unreadable {
			return nil, pinnedOpenError(cur.res.Release, sourceErr)
		}
		return nil, fmt.Errorf("%w: pinned release is still selected", core.ErrNotAvailable)
	}
	if deadInput {
		var version releasepolicy.VersionFallback
		if canSwapPick && m.startupHasOutput(s) {
			if hls, ok := m.deps.HLSLookup(s.id); ok && hls != nil {
				replaceable = true
				direct = false
				// Exact picks have no slot offer. Use the source's inspected
				// facts with the same equivalence rule as an offered slot.
				if s.offer.Release.ID == "" {
					version = releasepolicy.NewVersionFallback(core.VersionOffer{
						Release: cur.res.Release, Info: cur.infoSnapshot(),
					}, nil)
				}
			}
		}
		ctx = context.WithValue(ctx, unreadableInputRecoveryKey{}, version)
	}
	if !replaceable {
		if fo.stopOnFailure && !fo.startup && m.trySkipDamagedSegment(ctx, s, cur, at) {
			return cur, nil
		}
		if unreadable {
			if !deadInput {
				m.recordTimeline(s, TimelineEvent{
					Kind:    "error",
					Level:   "error",
					Failing: true,
					Message: "This version can't be played: the file is incomplete on your provider",
					Detail:  OwnerError(cur.sourceFailure()),
				})
			}
			return nil, fmt.Errorf("release %s: %w", cur.releaseID(), core.ErrVersionUnreadable)
		}
		return nil, fmt.Errorf("%w: selected release cannot be replaced", core.ErrNotAvailable)
	}
	if failovers >= m.opts.MaxFailovers && !fo.ownerBlocked {
		if fo.stopOnFailure && !fo.startup && m.trySkipDamagedSegment(ctx, s, cur, at) {
			return cur, nil
		}
		return nil, fmt.Errorf("%w: session %s gave up after %d failovers", core.ErrNotAvailable, s.id, failovers)
	}
	if errors.Is(sourceErr, debrid.ErrRateLimited) {
		fo.reason = "upstream rate limit: " + OwnerError(sourceErr)
	}
	log := m.log.With("session", s.id, "key", s.ident.key, "at", at)
	if !fo.encoder && !fo.ownerBlocked {
		log.Warn("failing over", "release", cur.res.Release.Name, "reason", fo.reason, "down", fo.down)
		failMsg := "Failing over from " + releaseLabel(cur.res.Release)
		if fo.down {
			failMsg = "Adapting down from " + releaseLabel(cur.res.Release)
		}
		m.recordTimeline(s, TimelineEvent{
			Kind:    "failover",
			Level:   "warn",
			Failing: true,
			Message: failMsg,
			Detail:  fo.reason,
		})
	}
	// An unexplained encoder exit can be a truncated file. Only a known
	// slowdown or provider outage gets the shorter slot cooldown.
	if !fo.encoder && !fo.ownerBlocked && core.IsExplicitVersionSlotSelector(s.prefer) {
		ttl := stalePreferTTL
		slow := fo.down || fo.stallRecovery
		if fo.stopOnFailure {
			var netErr net.Error
			slow = errors.Is(sourceErr, core.ErrSourceUnavailable) ||
				errors.Is(sourceErr, context.DeadlineExceeded) ||
				(errors.As(sourceErr, &netErr) && netErr.Timeout())
		}
		if slow && !unreadable && !truncatedSourceFailure(sourceErr) {
			ttl = slowSourceTTL
		}
		m.noteStaleReleaseFor(s.ident.key, cur.releaseID(), s.title, "", fo.reason, ttl)
	}
	if cur.res != nil {
		s.setAlternateMeta(cur.res)
	}

	s.mu.Lock()
	tried := slices.Clone(s.tried)
	if !slices.Contains(tried, cur.releaseID()) {
		tried = append(tried, cur.releaseID())
	}
	if !fo.encoder {
		s.tried = slices.Clone(tried)
	}
	if fo.down && !fo.repeatedStalls && !fo.startup {
		tried = append(tried, s.downTried...)
	}
	alternates := s.alternates
	s.mu.Unlock()

	oldInfo := cur.infoSnapshot()
	current := cur.res.Release
	current.Size = cur.src.Size()
	orderAlternates := func(alts []core.Release) []core.Release {
		if core.SingleOnDemandAddon(alts) != "" {
			return alts
		}
		if fo.down {
			return s.orderFallbackQuality(orderLowerBitrateFirst(alts, current))
		}
		if direct {
			// Identical-size reposts are worth checking before other
			// candidates when repairing a byte-range representation.
			ordered := orderExactSizeFirst(s.orderFallbackQuality(alts), current)
			if len(ordered) < 2 {
				return ordered
			}
			sortStableByRank(ordered, func(r core.Release) int {
				switch {
				case len(r.DebridCached) > 0 && !r.AddonMarkedUncached():
					return 0
				case r.AddonMarkedUncached():
					return 2
				default:
					return 1
				}
			})
			return ordered
		}
		return s.orderFallbackQuality(alts)
	}
	alternates = orderAlternates(alternates)
	if fo.encoder {
		// The current encoder is still producing output. Limit speculative
		// recovery to a single batch of already known alternatives, skipping
		// releases whose measured probe already rules out a video copy.
		alternates = withoutTried(alternates, tried)
		if m.deps.HLSLookup != nil {
			if hls, ok := m.deps.HLSLookup(s.id); ok && hls != nil {
				if !canSwapToVideoCopy(hls) {
					alternates = nil
				} else if p, ok := hls.(interface{ SwapWouldCopyVideo(core.MediaInfo) bool }); ok && len(alternates) > 0 {
					probeCtx := m.withPreloadedReleaseProbes(ctx, alternates)
					filtered := make([]core.Release, 0, len(alternates))
					for _, alt := range alternates {
						if facts, probed := m.cachedReleaseProbe(probeCtx, alt); probed && !facts.Estimated && !p.SwapWouldCopyVideo(facts) {
							continue
						}
						filtered = append(filtered, alt)
					}
					alternates = filtered
				}
			}
		}
		alternates = alternates[:min(len(alternates), failoverRaceWidth)]
		if len(alternates) > 0 {
			log.Info("searching alternates for compatible video copy", "release", cur.res.Release.Name, "reason", fo.reason)
		}
	}
	fallback := func(size int64) core.MediaInfo {
		info := oldInfo
		info.Size = size
		info.Estimated = true
		info.FormatStartTime = nil
		info.Keyframes = nil
		info.KeyframesSource = ""
		return info
	}
	curBps := replacementBps(cur, 0)
	// Keep input consumption and client output budgets independent.
	currentMeasured := fo.sourceMeasured
	clientBudget := float64(m.clientDeliveryBudget(s)) * (1000.0 / 8)
	outputBudget := func(sourceBudget float64) float64 {
		if clientBudget > 0 && (sourceBudget == 0 || clientBudget < sourceBudget) {
			return clientBudget
		}
		return sourceBudget
	}
	maxSourceBps := fo.sourceBps * 0.8
	maxOutputBps := 0.0
	if fo.down {
		maxOutputBps = outputBudget(maxSourceBps)
	}
	budgetSource := "unmeasured"
	if currentMeasured {
		budgetSource = "current"
	}
	var (
		g           *generation
		fallbackGen *generation // healthy alternate that needs a new playback decision
		remuxSwitch bool
		lastErr     error
	)
	if fo.down && !fo.repeatedStalls && !fo.startup {
		defer func() {
			if g == nil {
				s.noteDownTried(tried)
			}
		}()
	}
	var prepared *core.Resolution
	if fo.repairDeadline || fo.missingArticle || (fo.inputFailure && errors.Is(sourceErr, core.ErrArticleMissing)) {
		ctx = cur.withReadAheadAlternate(ctx)
	}
	if !fo.encoder && !fo.repeatedStalls {
		prepared = cur.takeDamageResolution(tried)
	}
	copyCandidate := func(next *generation) bool {
		hls, ok := m.deps.HLSLookup(s.id)
		if !ok || hls == nil {
			return false
		}
		p, ok := hls.(interface{ SwapWouldCopyVideo(core.MediaInfo) bool })
		return ok && p.SwapWouldCopyVideo(next.infoSnapshot())
	}
	trialAt := at
	acceptDown := func(ctx context.Context, next *generation) error {
		if !fo.down {
			return nil
		}
		bps := replacementBps(next, oldInfo.Duration)
		if bps <= 0 || bps >= curBps || (cur.src.Size() > 0 && next.src.Size() >= cur.src.Size()) {
			return fmt.Errorf("down-failover candidate is not a lower-bitrate smaller source (candidate %.0f B/s, current %.0f B/s): %w", bps, curBps, core.ErrNotAvailable)
		}
		budget, origin, release := maxSourceBps, budgetSource, cur.releaseID()
		if !currentMeasured && !fo.repeatedStalls {
			rate, err := m.trialReplacementRead(ctx, next, AlignTime(trialAt, oldInfo.Duration, next.infoSnapshot().Duration), bps)
			if err != nil {
				return err
			}
			next.trialSourceBps = rate
			budget, origin, release = rate*0.8, "candidate", next.releaseID()
		}
		log.Debug("down-failover source budget", "budgetSource", origin, "budgetRelease", release,
			"candidateRelease", next.releaseID(), "candidateBps", int64(bps), "sourceBudgetBps", int64(budget))
		if origin != "unmeasured" && bps > budget {
			return fmt.Errorf("down-failover candidate exceeds %s source budget (candidate %.0f B/s, budget %.0f B/s): %w", origin, bps, budget, core.ErrNotAvailable)
		}
		return nil
	}
	if fo.down && !fo.repeatedStalls {
		g = m.joinSpeedAlternate(ctx, cur, tried)
		if g != nil {
			err := acceptDown(ctx, g)
			if err == nil {
				err = m.preflightSwap(ctx, s, g)
			}
			if err != nil {
				log.Debug("prepared alternate rejected", "release", g.res.Release.Name, "err", err)
				tried = append(tried, g.releaseID())
				m.dropGeneration(g)
				g = nil
			}
		}
	}
	var preferCopy func(*generation) bool
	if !direct && !fo.encoder {
		if hls, ok := m.deps.HLSLookup(s.id); ok && hls != nil {
			if p, ok := hls.(interface{ SwapWouldCopyVideo(core.MediaInfo) bool }); ok {
				preferCopy = func(next *generation) bool { return p.SwapWouldCopyVideo(next.infoSnapshot()) }
			}
		}
	}
	var budget *failoverBudget
	if m.opts.MaxAttempts > 0 {
		budget = &failoverBudget{remaining: m.opts.MaxAttempts}
	}
	const maxStartupCandidates = 6
	if g == nil && !direct && prepared == nil && !s.isKind() {
		// Any healthy alternate continues an encoder session, so open
		// several at once instead of stalling through each broken one.
		var failed []string
		width := failoverRaceWidth
		var accept func(context.Context, *generation) error
		if fo.down {
			width = 2
			accept = acceptDown
		}
		if fo.encoder {
			accept = func(_ context.Context, next *generation) error {
				if !copyCandidate(next) {
					return errReplacementNeedsEncoding
				}
				return nil
			}
		}
		raceAlternates := alternates
		if fo.startup {
			raceAlternates = withoutTried(alternates, tried)
			raceAlternates = raceAlternates[:min(len(raceAlternates), maxStartupCandidates)]
		}
		g, failed, lastErr = m.raceGenerations(ctx, s, tried, raceAlternates, fallback, width, accept, preferCopy, true, budget)
		if transientDatabaseOpen(lastErr) {
			return nil, preparingOpen(lastErr)
		}
		if err := ctx.Err(); err != nil {
			if g != nil {
				m.dropGeneration(g)
				fo.stopOnFailure = false // The replacement never reached the encoder.
			}
			return nil, err
		}
		tried = append(tried, failed...)
	}
	search := searchAllAlternates
	if fo.encoder {
		search = searchKnownAlternates
	} else if fo.repeatedStalls {
		search = searchStallRecovery
	} else if fo.sourceStarved && beforePicture {
		search = searchSlowStartup
	}
	const maxFailoverMorePasses = 8
	const maxHLSSwapAttempts = 3
	var newInfo core.MediaInfo
	var hasHLS bool
	var releaseClaim func()
	var usenetLimitErr error
	defer func() {
		if releaseClaim != nil {
			releaseClaim()
		}
	}()
	for hlsSwapAttempt := 0; ; hlsSwapAttempt++ {
		var copySearchCtx context.Context
		var copySearchCancel context.CancelFunc
		morePasses := 0
		for attempt := 0; g == nil && !(fo.down && direct && !fo.startup && !s.canRestartDirectPlay()) && budget.available() && (!fo.startup || attempt < maxStartupCandidates); attempt++ {
			attemptCtx := ctx
			if copySearchCtx != nil {
				attemptCtx = copySearchCtx
			}
			if ctx.Err() != nil {
				if copySearchCancel != nil {
					copySearchCancel()
				}
				// The copy-preference retry skips the post-failure check
				// below; never start another candidate's search or open.
				if fallbackGen != nil {
					m.dropGeneration(fallbackGen)
				}
				return nil, ctx.Err()
			}
			var (
				res *core.Resolution
				err error
			)
			if s.isKind() {
				budget.charge()
				g, res, err = m.openKindCandidate(attemptCtx, s, tried, fallback)
				if err != nil && res == nil {
					lastErr = err
					break
				}
			} else {
				res = prepared
				prepared = nil
				if res == nil {
					res, err = m.nextResolutionWithBudget(attemptCtx, s, &tried, nil, alternates, search, budget)
				} else {
					budget.charge()
				}
				if err != nil {
					if errors.Is(err, core.ErrMoreCandidates) && attemptCtx.Err() == nil && morePasses < maxFailoverMorePasses {
						morePasses++
						alternates = nil
						attempt--
						continue
					}
					lastErr = err
					break
				}
				g, err = m.openGenerationRetryDatabase(attemptCtx, s, res, fallback)
			}
			if err == nil {
				if perr := m.preflightSwap(attemptCtx, s, g); perr != nil {
					m.dropGeneration(g)
					g, err = nil, perr
				}
			}
			if err == nil && fo.encoder && !copyCandidate(g) {
				m.dropGeneration(g)
				g, err = nil, errReplacementNeedsEncoding
			}
			if err == nil {
				err = acceptDown(attemptCtx, g)
				if err != nil {
					m.dropGeneration(g)
					g = nil
				}
			}
			// Every newly opened file needs a fresh representation. Keep it
			// available for a remux restart while applying the stall grace.
			if err == nil && direct {
				if fallbackGen == nil || s.compareFallbackQuality(g.res.Release, fallbackGen.res.Release) < 0 {
					if fallbackGen != nil {
						m.dropGeneration(fallbackGen)
					}
					fallbackGen = g
				} else {
					m.dropGeneration(g)
				}
				g = nil
				err = fmt.Errorf("the replacement is ready and needs a playback restart: %w", core.ErrNotAvailable)
				if fallbackGen != nil {
					lastErr = err
					break
				}
			}
			if err == nil && !direct && fallbackGen != nil && s.compareFallbackQuality(g.res.Release, fallbackGen.res.Release) > 0 {
				m.dropGeneration(g)
				g = nil
				break
			}
			if err == nil && preferCopy != nil && !preferCopy(g) {
				if fallbackGen == nil {
					fallbackGen = g
					copySearchCtx, copySearchCancel = context.WithTimeout(ctx, 500*time.Millisecond)
				} else {
					m.dropGeneration(g)
				}
				g = nil
				tried = append(tried, res.Release.ID)
				if len(res.Alternates) > 0 {
					alternates = res.Alternates
				}
				continue
			}
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				if copySearchCancel != nil {
					copySearchCancel()
				}
				if fallbackGen != nil {
					m.dropGeneration(fallbackGen)
				}
				return nil, ctx.Err()
			}
			if transientDatabaseOpen(err) {
				if copySearchCancel != nil {
					copySearchCancel()
				}
				if fallbackGen != nil {
					m.dropGeneration(fallbackGen)
				}
				return nil, preparingOpen(err)
			}
			lastErr = err
			if isNeedsEncodingRejection(err) {
				log.Debug("failover candidate requires video encoding", "release", res.Release.Name, "err", err)
			} else {
				log.Warn("failover candidate failed", "release", res.Release.Name, "err", err)
			}
			tried = append(tried, res.Release.ID)
			if len(res.Alternates) > 0 {
				alternates = res.Alternates
			}
			alternates = orderAlternates(alternates)
		}
		if copySearchCancel != nil {
			copySearchCancel()
		}
		if g == nil && fo.stallRecovery && direct && !fo.encoder && !fo.down {
			if fo.stillNeeded != nil && !fo.stillNeeded() {
				// Progress during the candidate search already cleared the
				// stall: leave recovery as it is without spending the grace,
				// and close the opened fallback this call owns — like the
				// cancellation paths, nothing downstream sees it.
				if fallbackGen != nil {
					m.dropGeneration(fallbackGen)
				}
				return cur, nil
			}
			if s.takeStallContinue(cur) {
				// A CDN edge that stalls mid-file usually recovers in tens of
				// seconds, and the alternates that just failed dial the same
				// provider network. One continuation keeps a cached, previously
				// healthy release under repair instead of handing the client a
				// remux restart across the same failing hosts. The grace is one
				// per playback session, not per outage.
				if fallbackGen != nil {
					m.dropGeneration(fallbackGen)
				}
				log.Warn("media host stalled; continuing the original release", "release", cur.res.Release.Name, "lastErr", lastErr)
				return cur, nil
			}
		}
		if g == nil && fo.down && direct && !fo.startup && !s.canRestartDirectPlay() {
			if fallbackGen != nil {
				m.dropGeneration(fallbackGen)
				fallbackGen = nil
			}
			if !unreadable && s.takeStallContinue(cur) {
				log.Warn("retaining direct-play release; client cannot restart onto remux", "release", cur.res.Release.Name)
				return cur, nil
			}
		}
		if g == nil && fallbackGen != nil {
			// Keep the healthy alternate available for the next decision.
			g, fallbackGen = fallbackGen, nil
			if direct {
				remuxSwitch = true
				log.Warn("direct-play replacement changes representation; switching to remux", "release", g.res.Release.Name)
			}
		}
		if fallbackGen != nil {
			m.dropGeneration(fallbackGen)
			fallbackGen = nil
		}
		if g == nil {
			if fo.stillNeeded != nil && !fo.stillNeeded() {
				return cur, nil
			}
			if usenetLimitErr != nil && ctx.Err() == nil {
				return cur, usenetLimitErr
			}
			if !fo.startup && maxOutputBps > 0 && !direct && ctx.Err() == nil {
				if err := m.reduceOutputBitrate(ctx, s, cur, int(maxOutputBps*8/1000)); err == nil {
					return cur, nil
				} else if !errors.Is(err, core.ErrNotAvailable) {
					lastErr = err
				}
			}
			if fo.stopOnFailure && !fo.startup && m.trySkipDamagedSegment(ctx, s, cur, at) {
				return cur, nil
			}
			if s.offer.Release.ID != "" && core.SourceRetryAt(lastErr).IsZero() {
				lastErr = s.offer.Unavailable()
			} else if lastErr == nil {
				lastErr = core.ErrNotAvailable
			}
			if fo.quietFailure {
				log.Debug("failover found no working release", "err", lastErr)
			} else if !fo.startup && !deadInput && core.SourceRetryAt(lastErr).IsZero() {
				log.Error("failover found no working release", "err", lastErr)
				m.recordTimeline(s, TimelineEvent{
					Kind:    "failover",
					Level:   "warn",
					Failing: true,
					Message: "Playback recovery found no working alternate",
					Detail:  fo.reason,
				})
				m.emitEvent("error", s, lastErr)
			}
			if fo.down && !fo.repeatedStalls && !fo.startup {
				m.noteFailedDownFailover(s, tried)
			}
			return nil, fmt.Errorf("playback: failover: %w", lastErr)
		}

		if fo.stillNeeded != nil && !fo.stillNeeded() {
			m.dropGeneration(g)
			return cur, nil
		}
		var err error
		releaseClaim, err = m.claimUsenetStream(ctx, s, g)
		if err != nil {
			m.dropGeneration(g)
			if !errors.Is(err, core.ErrStreamLimit) || ctx.Err() != nil {
				return cur, err
			}
			// A full Usenet pool only rules out this candidate. Keep
			// searching for another delivery source.
			usenetLimitErr = err
			tried = append(tried, g.releaseID())
			if len(g.res.Alternates) > 0 {
				alternates = orderAlternates(g.res.Alternates)
			}
			g = nil
			remuxSwitch = false
			hlsSwapAttempt-- // No encoder swap was attempted.
			continue
		}

		// An HLS session restarts ffmpeg on fresh headers.
		hls, foundHLS := m.deps.HLSLookup(s.id)
		hasHLS = foundHLS && hls != nil
		if hasHLS {
			remuxSwitch = false
		}

		// Take the replacement pin before it is handed to the encoder. Stop can
		// race the handoff; until publication this function owns the extra pin.
		m.pinLive(g.releaseID())
		newInfo = g.infoSnapshot()
		if !hasHLS {
			break
		}
		var seekAt time.Time
		if source, ok := hls.(core.RecoveryBufferSource); ok {
			seekAt = source.RecoveryBuffer().SeekAt
		}
		if position, ok := hls.(core.PlaybackPosition); ok && fo.followPlayer {
			// Read only now: the player may have sought while candidates
			// were being opened.
			requested := position.RequestedPosition()
			log.Info("failover follows player", "requested", requested)
			at = requested
		}
		target := m.alignForFailover(ctx, s, cur, g, at)
		swap := hls.SwapInput
		if buffered, ok := hls.(core.BufferedInputSwapper); ok && fo.preserveBuffer && target == at {
			if source, ok := hls.(core.RecoveryBufferSource); ok {
				boundary := source.RecoveryBuffer().ReadyUntil
				// Check the handoff itself, not only a zero playhead where PAL
				// speed corrections and different edits can happen to agree.
				if boundary > at && boundary < newInfo.Duration && m.alignForFailover(ctx, s, cur, g, boundary) == boundary {
					swap = buffered.SwapInputBuffered
				}
			}
		}
		var swapCtx context.Context
		var cancelSwap context.CancelFunc
		if fo.startup {
			swapCtx, cancelSwap = context.WithTimeout(ctx, 10*time.Second)
		} else {
			swapCtx, cancelSwap = context.WithCancel(ctx)
		}
		stopCancel := context.AfterFunc(s.stopCtx, cancelSwap)
		err = swap(core.WithReplacementRelease(swapCtx, g.releaseID()), m.urlFor(g), newInfo, target)
		if err == nil {
			if ready, ok := hls.(core.ReplacementOutputWaiter); ok {
				readyCtx, cancelReady := context.WithTimeout(swapCtx, 30*time.Second)
				err = ready.WaitForReplacementOutput(readyCtx, m.urlFor(g))
				if err == nil {
					elapsed := time.Since(started)
					m.swapLatency.observe(elapsed)
					log.Info("replacement output contiguous", "release", g.releaseID(), "elapsed", elapsed, "sourceReserveTarget", m.swapLatency.target())
					if !fo.startup && !fo.stopOnFailure {
						// Keep the previous source briefly where rollback is
						// allowed. A permanently failed input cannot be reused.
						timer := time.NewTimer(time.Second)
						select {
						case <-timer.C:
						case <-readyCtx.Done():
							err = readyCtx.Err()
						}
						timer.Stop()
						if err == nil {
							err = ready.WaitForReplacementOutput(readyCtx, m.urlFor(g))
						}
					}
				}
				cancelReady()
			}
		}
		stopCancel()
		cancelSwap()
		if errors.Is(err, core.ErrReplacementSuperseded) {
			// A seek abandons the old boundary. Do not roll it back.
			if state, ok := hls.(core.InputSwapState); ok {
				switch state.CurrentSwapInput() {
				case m.urlFor(g):
					err = nil
				case m.urlFor(cur):
					if !deadInput {
						m.dropGeneration(g)
						m.unpinLive(g.releaseID())
						return cur, nil
					}
				}
			}
		}
		if err == nil && fo.startup {
			err = ctx.Err()
		}
		if err == nil {
			if fo.down {
				budget := maxOutputBps
				if g.trialSourceBps > 0 {
					budget = outputBudget(g.trialSourceBps * 0.8)
				}
				if adaptive, ok := hls.(core.AdaptiveBitrateCapper); ok && budget > 0 {
					if _, capErr := adaptive.CapAdaptiveBitrate(m.urlFor(g), int(budget*8/1000)); capErr != nil {
						log.Debug("adaptive bitrate cap could not be applied after source replacement", "err", capErr)
					}
				}
			}
			break
		}
		changed := false
		if state, ok := hls.(core.InputSwapState); ok {
			changed = state.CurrentSwapInput() == m.urlFor(g)
		}
		// Never roll back to an input that already failed encoder input
		// (fo.stopOnFailure): rolling back revives the broken source and
		// ping-pongs forever with the failing replacement (#694).
		rolledBack := changed && !fo.stopOnFailure && m.rollbackHLS(s, hls, cur, g, at, seekAt)
		releaseClaim()
		releaseClaim = nil
		failedID := g.releaseID()
		if permanentSourceFailure(g.sourceFailure()) {
			m.forgetUnreadable(s, g, fo.reason)
		}
		m.dropGeneration(g)
		m.unpinLive(failedID)
		tried = append(tried, failedID)
		if fo.down && !fo.repeatedStalls && !fo.startup {
			m.noteFailedDownFailover(s, tried)
		} else if fo.encoder {
			m.noteTriedReleases(s, []string{failedID})
		} else {
			m.noteTriedReleases(s, tried)
		}
		if rolledBack {
			s.resetSpeed(m.now(), m.opts.SpeedGrace)
			return cur, nil
		}
		if fo.stopOnFailure {
			lastErr = err
			if ctx.Err() == nil && hlsSwapAttempt+1 < maxHLSSwapAttempts && !errors.Is(err, core.ErrEncoderExhausted) {
				log.Warn("hls replacement failed; trying next release", "release", failedID, "err", err, "attempt", hlsSwapAttempt+1)
				g = nil
				remuxSwitch = false
				continue
			}
			if !fo.startup && m.trySkipDamagedSegment(ctx, s, cur, at) {
				return cur, nil
			}
			log.Error("hls input swap failed", "err", err)
			return cur, fmt.Errorf("playback: swap hls input: %w", err)
		}
		if changed {
			m.Stop(s.id) // never leave an encoder pointed at a revoked input
		}
		log.Error("hls input swap failed", "err", err)
		return cur, fmt.Errorf("playback: swap hls input: %w", err)
	}

	// Pin before publishing g: a Stop right after the swap unpins s.cur,
	// and must find this pin rather than leave one taken later behind.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		m.dropGeneration(g)
		m.unpinLive(g.releaseID())
		return nil, fmt.Errorf("playback: session %s ended: %w", s.id, core.ErrNotFound)
	}
	if err := ctx.Err(); !hasHLS && err != nil {
		s.mu.Unlock()
		m.dropGeneration(g)
		m.unpinLive(g.releaseID())
		fo.stopOnFailure = false
		return nil, err
	}
	// Publish the new generation and its restart requirement together. Readers
	// using the original URL must never see incompatible replacement bytes.
	if !hasHLS && (s.decision == core.DecisionDirectPlay || fo.strictDirect) && g != s.virtualGen {
		remuxSwitch = true
	}
	g.historyReason, g.historyFailover = "Switched from "+releaseLabel(cur.res.Release)+": "+fo.reason, true
	s.cur = g
	if remuxSwitch {
		s.requiresRemux = true
		s.directRestartAt = AlignTime(at, oldInfo.Duration, newInfo.Duration)
	}
	s.failovers++
	if fo.down {
		s.downFailovers++
	}
	// Racers that failed after the winner may already have been recorded.
	if fo.encoder {
		tried = []string{cur.releaseID()}
	}
	for _, id := range tried {
		if !slices.Contains(s.tried, id) {
			s.tried = append(s.tried, id)
		}
	}
	if len(g.res.Alternates) > 0 {
		s.alternates = g.res.Alternates
	} else {
		s.alternates = withoutTried(alternates, append(slices.Clone(s.tried), g.releaseID()))
	}
	s.mu.Unlock()

	if rec, ok := m.deps.Cache.(core.CacheProvenanceRecorder); ok && g.src != nil {
		rec.RecordProvenance(core.CacheProvenance{ReleaseID: g.releaseID(), RatingKey: g.res.Title, File: g.src.Name(), Size: g.src.Size(), Source: releaseLabel(g.res.Release), Indexer: g.res.Release.Indexer, Origin: sourceOrigin(g.src, g.res.Release), Cause: core.CacheCauseFailover})
	}

	m.mu.Lock()
	delete(m.tokens, s.id+"/"+cur.token)
	m.mu.Unlock()
	cur.retire()
	m.unpinLive(cur.releaseID())
	m.saveResume(ctx, s, g)
	s.resetSpeed(m.now(), m.opts.SpeedGrace)

	if fo.down {
		m.recordTimeline(s, TimelineEvent{
			Kind:    "quality",
			Level:   "warn",
			Failing: true,
			Message: "Switched to lower-bitrate release " + releaseLabel(g.res.Release),
			Detail:  strings.TrimPrefix(fo.reason+" · "+timelineOpenedDetail(newInfo, g.res.Release, g.src.Size()), " · "),
		})
		m.emitSourceFailover(s, cur, g, true, fo.reason)
		m.emitEvent("downfailover", s, nil)
	} else {
		detail := strings.TrimPrefix(fo.reason+" · "+timelineOpenedDetail(newInfo, g.res.Release, g.src.Size()), " · ")
		if remuxSwitch {
			if detail != "" {
				detail += " · switching to remux"
			} else {
				detail = "switching to remux"
			}
		}
		m.recordTimeline(s, TimelineEvent{
			Kind:    "failover",
			Level:   "info",
			Message: "Switched to " + releaseLabel(g.res.Release),
			Detail:  detail,
		})
		m.emitSourceFailover(s, cur, g, false, fo.reason)
		m.emitEvent("failover", s, nil)
	}
	finalBudgetSource, budgetRelease, measured := budgetSource, cur.releaseID(), fo.sourceBps
	if g.trialSourceBps > 0 {
		finalBudgetSource, budgetRelease, measured = "candidate", g.releaseID(), g.trialSourceBps
	}
	log.Info("failed over", "release", g.res.Release.Name, "size", g.src.Size(), "duration", newInfo.Duration, "remuxSwitch", remuxSwitch,
		"reason", fo.reason, "chosen_score", g.res.Release.Score, "previous_score", cur.res.Release.Score,
		"candidateBps", int64(replacementBps(g, oldInfo.Duration)), "budgetSource", finalBudgetSource, "budgetRelease", budgetRelease,
		"measuredSourceBps", int64(measured), "sourceBudgetBps", int64(measured*0.8))
	if remuxSwitch {
		return g, errRequireRemux
	}
	return g, nil
}

// noteTriedReleases records release IDs that failed to open or swap so later
// failovers never loop back to the same failing candidates (#694).
func (m *Manager) noteTriedReleases(s *session, tried []string) {
	if s == nil || len(tried) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	for _, id := range tried {
		if id != "" && !slices.Contains(s.tried, id) {
			s.tried = append(s.tried, id)
		}
	}
}

// trySkipDamagedSegment asks an HLS encoder session to advance past a bounded
// corrupt mid-stream segment range on the current source when no alternate
// release recovered the segment.
func (m *Manager) trySkipDamagedSegment(ctx context.Context, s *session, cur *generation, at time.Duration) bool {
	if at <= 0 || cur == nil || cur.sourceFailure() != nil || cur.articleMissing.Load() {
		return false
	}
	hls, ok := m.deps.HLSLookup(s.id)
	if !ok || hls == nil {
		return false
	}
	skipper, ok := hls.(core.DamagedSegmentSkipper)
	if !ok {
		return false
	}
	skipCtx, cancelSkip := context.WithCancel(ctx)
	stopCancel := context.AfterFunc(s.stopCtx, cancelSkip)
	err := skipper.SkipDamagedSegment(core.WithReplacementRelease(skipCtx, cur.releaseID()), m.urlFor(cur), cur.infoSnapshot(), at)
	stopCancel()
	cancelSkip()
	if err != nil {
		m.log.Warn("damaged segment skip failed", "session", s.id, "at", at, "err", err)
		return false
	}
	return true
}

// rollbackHLS only returns to a source that is still open, compatible and
// responds at the current playback window. It never revives a failed source
// or a timeline abandoned by a seek.
func (m *Manager) rollbackHLS(s *session, hls core.HLSSession, old, replacement *generation, at time.Duration, seekAt time.Time) bool {
	if s.isClosed() || s.current() != old || old.sourceFailure() != nil || old.articleMissing.Load() || !old.acquire() {
		return false
	}
	defer old.release()
	ctx, cancel := context.WithTimeout(s.stopCtx, 3*time.Second)
	defer cancel()
	if m.preflightSwap(ctx, s, old) != nil {
		return false
	}
	if buffer, ok := hls.(core.RecoveryBufferSource); ok {
		b := buffer.RecoveryBuffer()
		if b.SeekAt != seekAt || m.alignForFailover(ctx, s, replacement, old, b.Position) != b.Position || m.alignForFailover(ctx, s, replacement, old, b.ReadyUntil) != b.ReadyUntil {
			return false
		}
		at = b.Position
	}
	tm := old.timeMapSnapshot()
	off := tm.KeyframeOffsetAt(at)
	if off < 0 || off >= old.src.Size() {
		return false
	}
	p := make([]byte, min(int64(32<<10), old.src.Size()-off))
	var n int
	var err error
	if reader, ok := old.src.(core.PrefetchReaderAt); ok {
		n, err = reader.ReadAtPrefetchContext(ctx, p, off)
	} else if reader, ok := old.src.(core.ContextReaderAt); ok {
		n, err = reader.ReadAtContext(ctx, p, off)
	} else {
		return false
	}
	if err != nil || n != len(p) || ctx.Err() != nil || s.isClosed() || s.current() != old {
		return false
	}
	ctx = core.WithReplacementRelease(ctx, old.releaseID())
	if buffered, ok := hls.(core.BufferedInputSwapper); ok {
		err = buffered.SwapInputBuffered(ctx, m.urlFor(old), old.infoSnapshot(), at)
	} else {
		err = hls.SwapInput(ctx, m.urlFor(old), old.infoSnapshot(), at)
	}
	return err == nil
}

// alignForFailover maps a failover timestamp between releases: through
// the optional dialogue TimelineAligner (300ms budget) when wired, else
// duration-based AlignTime (PAL rule).
func (m *Manager) alignForFailover(ctx context.Context, s *session, from, to *generation, at time.Duration) time.Duration {
	fromDur := from.infoSnapshot().Duration
	toDur := to.infoSnapshot().Duration
	if m.deps.Aligner != nil && from.res != nil && to.res != nil {
		req := core.AlignRequest{
			Key:          s.ident.key,
			From:         from.res.Release,
			To:           to.res.Release,
			FromDuration: fromDur,
			ToDuration:   toDur,
		}
		type result struct {
			mapped time.Duration
			ok     bool
		}
		ch := make(chan result, 1)
		actx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		go func() {
			mapped, ok := m.deps.Aligner.AlignTime(actx, req, at)
			ch <- result{mapped, ok}
		}()
		select {
		case r := <-ch:
			cancel()
			if r.ok {
				if r.mapped < 0 {
					return 0
				}
				if toDur > 0 && r.mapped > toDur {
					return toDur
				}
				return r.mapped
			}
		case <-actx.Done():
			cancel()
			m.log.Debug("timeline aligner timed out; using duration alignment", "session", s.id)
		}
	}
	return AlignTime(at, fromDur, toDur)
}

// orderExactSizeFirst stably moves candidates whose known size matches
// the failing release (identical reposts — same size, then same name,
// then same group) ahead of rank order for direct-play failover.
func orderExactSizeFirst(alts []core.Release, cur core.Release) []core.Release {
	if cur.Size <= 0 || len(alts) < 2 {
		return alts
	}
	out := slices.Clone(alts)
	rank := func(r core.Release) int {
		switch {
		case r.Size == cur.Size && r.Name == cur.Name:
			return 0
		case r.Size == cur.Size && r.Info.Group != "" && r.Info.Group == cur.Info.Group:
			return 1
		case r.Size == cur.Size:
			return 2
		}
		return 3
	}
	sortStableByRank(out, rank)
	return out
}

// orderLowerBitrateFirst stably moves candidates of known smaller size
// (lower bitrate at equal duration) ahead for down-failover, keeping the
// resolver's ranking within each group.
func orderLowerBitrateFirst(alts []core.Release, cur core.Release) []core.Release {
	if cur.Size <= 0 || len(alts) < 2 {
		return alts
	}
	out := slices.Clone(alts)
	rank := func(r core.Release) int {
		if r.Size > 0 && r.Size < cur.Size {
			return 0
		}
		return 1
	}
	sortStableByRank(out, rank)
	return out
}

func sortStableByRank(rs []core.Release, rank func(core.Release) int) {
	for i := 1; i < len(rs); i++ {
		for j := i; j > 0 && rank(rs[j]) < rank(rs[j-1]); j-- {
			rs[j], rs[j-1] = rs[j-1], rs[j]
		}
	}
}

func withoutTried(rs []core.Release, tried []string) []core.Release {
	var out []core.Release
	for _, r := range rs {
		if !slices.Contains(tried, r.ID) {
			out = append(out, r)
		}
	}
	return out
}

func containerFromName(name string) string {
	switch ct := contentTypeFor("", name); ct {
	case "video/x-matroska", "audio/x-matroska":
		return "mkv"
	case "video/mp4", "audio/mp4":
		return "mp4"
	case "video/mp2t":
		return "mpegts"
	case "video/x-msvideo":
		return "avi"
	case "video/webm", "audio/webm":
		return "webm"
	case "audio/flac":
		return "flac"
	case "audio/mpeg":
		return "mp3"
	case "audio/aac":
		return "aac"
	case "audio/ogg":
		return "ogg"
	case "audio/wav":
		return "wav"
	case "audio/aiff":
		return "aiff"
	case "audio/x-ms-wma":
		return "wma"
	}
	return ""
}

// ---------------------------------------------------------------------------
// Resume records

// resumeResolution rebuilds a Resolution from the stored resume record when
// it was resolved for the same profile selection key (configured
// definition, pre-clamp) and, when the profile compares original-language
// audio, the same catalogue language. Legacy records store a plain name,
// never match, and are replaced by the fresh resolution's record. A
// language mismatch drops the memory for this new selection; it does not
// change a stream that is already open.
func (m *Manager) resumeResolution(ctx context.Context, userID int64, key core.RatingKey, profile core.QualityProfile, caps core.ClientCaps, originalLanguage string) *core.Resolution {
	return m.loadResumeResolution(ctx, userID, key, profile, caps, originalLanguage, false)
}

// A previous profile's payload can be ranked again by Auto before playback.
func (m *Manager) loadResumeResolution(ctx context.Context, userID int64, key core.RatingKey, profile core.QualityProfile, caps core.ClientCaps, originalLanguage string, allowOldProfile bool) *core.Resolution {
	if m.resume == nil || m.deps.Availability.Down() {
		return nil
	}
	if res := m.resume.rememberedResolution(userID, key, profile, profileKey(profile), originalLanguage, caps); res != nil && !m.releaseBlocked(ctx, res.Release.ID) && m.resumeSourceAllowed(res.Release) {
		return res
	}
	rec, err := m.resume.get(ctx, userID, key)
	if err != nil {
		m.log.Warn("resume lookup failed", "err", err)
		return nil
	}
	if rec == nil || m.releaseBlocked(ctx, rec.releaseID) || (!allowOldProfile && rec.profile != profileKey(profile)) || !rememberedOriginalAudioCurrent(profile, rec.originalLanguage, originalLanguage, rec.release) || !offlineSourceFits(rec.release, caps, rec.size, rec.duration) || !m.resumeSourceAllowed(rec.release) || !sourceFitsBitrate(rec.size, rec.duration, 0, caps.BroadcastBitrateKbps) {
		return nil
	}
	if caps.BroadcastBitrateKbps > 0 && (rec.size <= 0 || rec.duration <= 0) {
		return nil
	}
	if caps.BroadcastBitrateKbps > 0 {
		file := rec.release
		file.Size = rec.size
		if !releasepolicy.ChannelSourceAllowed(file, rec.duration, caps.BroadcastBitrateKbps) {
			return nil
		}
	}
	nzb, err := m.resume.readResumeNZB(ctx, rec)
	if err != nil {
		m.log.Warn("stored nzb unreadable; resolving afresh", "release", rec.releaseID, "err", err)
		return nil
	}
	m.log.Debug("loaded stored release for playback consideration", "key", key, "release", rec.release.Name)
	return &core.Resolution{Title: key, ProfileIdentity: rec.profile, Release: rec.release, NZB: nzb, HealthVerified: rec.healthVerified, ResolvedAt: rec.updatedAt, VersionSelector: rec.versionSelector}
}

// saveResume remembers the release now serving a session.
func (m *Manager) saveResume(ctx context.Context, s *session, g *generation) {
	info := g.infoSnapshot()
	if g.res != nil {
		m.noteSelectionProbe(s.ident.key, g.res, info)
	}
	if s.ident.key.IsPluginKey() {
		m.noteItemProbeMemory(s.ident.key, info)
	}
	steppedDownSlot := core.IsExplicitVersionSlotSelector(s.prefer) && g.res != nil && !g.res.MatchesVersion(s.prefer)
	if m.resume == nil || g.res == nil || len(g.res.NZB) == 0 || steppedDownSlot {
		if m.resume != nil && g.res != nil && len(g.res.NZB) == 0 && !steppedDownSlot {
			m.forgetOtherResume(s.ident.userID, s.ident.key, g.res.Release.ID)
		}
		if g.res != nil || s.ident.key.IsPluginKey() {
			var rel core.Release
			var nzb []byte
			if g.res != nil {
				rel = g.res.Release
				if len(g.res.NZB) > 0 {
					nzb = append([]byte(nil), g.res.NZB...)
				}
			}
			key := s.ident.key
			m.beginResumeSave()
			go func() {
				defer m.endResumeSave()
				pctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if rel.ID != "" || rel.InfoHash != "" || rel.ContentID != "" {
					m.persistReleaseProbe(pctx, rel, nzb, info)
				}
				if key.IsPluginKey() {
					m.persistItemProbe(pctx, key, info)
				}
			}()
		}
		return
	}
	selector := ""
	if isAutoVersionSelector(s.prefer) && core.IsExplicitVersionSlotSelector(g.res.VersionSelector) {
		selector = g.res.VersionSelector
	}
	if s.prefer != "" && !isAutoVersionSelector(s.prefer) && g.res.MatchesVersion(s.prefer) {
		if g.res.VersionSelector != "" && !isAutoVersionSelector(g.res.VersionSelector) {
			selector = g.res.VersionSelector
		} else {
			// A slot's listed release opened exactly records the slot.
			selector = s.recordedSelector(g.res)
		}
		if selector == core.VersionCopySelector {
			selector = g.releaseID()
		}
	}
	rec := resumeRecord{
		userID:           s.ident.userID,
		key:              s.ident.key,
		release:          g.res.Release,
		profile:          s.profileKey,
		originalLanguage: s.originalLanguage,
		versionSelector:  selector,
		size:             g.src.Size(),
		duration:         info.Duration,
		healthVerified:   g.res.HealthVerified,
		updatedAt:        m.now(),
	}
	nzb := append([]byte(nil), g.res.NZB...)
	addon, _ := sharedInner(g.src).(interface {
		AddonResumePayload() (debrid.Payload, <-chan struct{})
	})
	var addonChanged <-chan struct{}
	if addon != nil {
		var current debrid.Payload
		current, addonChanged = addon.AddonResumePayload()
		if current.URL != "" {
			nzb = current.Encode()
		}
	}
	points := append([]core.KeyframePoint(nil), info.Keyframes...)
	var liveProbe *probeCache
	if facts, ok := persistedProbeFacts(info); ok {
		liveProbe = &probeCache{
			releaseID:    rec.release.ID,
			info:         facts,
			points:       indexPointsOf(points),
			pointsSource: info.KeyframesSource,
			needsAugment: true,
			nzbHash:      nzbHash(nzb),
		}
	}
	// The next prepare reads this copy. The durable row, including its NZB
	// rename, follows after the response so a slow disk cannot stall it.
	rec.selectionVersion = m.resume.nextSelectionVersion(rec.updatedAt)
	liveGen := m.resume.noteLive(rec, nzb, liveProbe)
	m.beginResumeSave()
	go func() {
		func() {
			defer m.endResumeSave()
			// If the background fill ran before this write, its UPDATE could
			// find no selection yet. Read the index after taking the same lock
			// so either this insert or the late write always carries it.
			g.resumeWriteMu.Lock()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			indexed := g.infoSnapshot()
			savedInfo := info
			savedInfo.Keyframes, savedInfo.KeyframesSource = indexed.Keyframes, indexed.KeyframesSource
			err := m.storePlayingResume(ctx, rec, nzb, savedInfo)
			g.resumeWriteMu.Unlock()
			if err != nil {
				m.log.Warn("save resume record failed", "key", rec.key, "err", err)
			}
			m.persistReleaseProbe(ctx, rec.release, nzb, savedInfo)
			if rec.key.IsPluginKey() {
				m.persistItemProbe(ctx, rec.key, info)
			}
		}()
		liveHash := nzbHash(nzb)
		for addonChanged != nil && g.ctx != nil {
			select {
			case <-g.ctx.Done():
				return
			case <-addonChanged:
			}
			var current debrid.Payload
			current, addonChanged = addon.AddonResumePayload()
			if current.URL == "" {
				continue
			}
			next := current.Encode()
			if bytes.Equal(next, nzb) {
				continue
			}
			m.mu.Lock()
			if m.closed {
				m.mu.Unlock()
				return
			}
			m.beginResumeSave()
			m.mu.Unlock()
			rec.previousHash = liveHash
			if !m.resume.refreshLiveTarget(liveGen, rec, next) {
				m.endResumeSave()
				return
			}
			liveHash = nzbHash(next)
			rec.previousHash = nzbHash(nzb)
			var info core.MediaInfo
			scope := rec.release.SelectedFileScope()
			if boundProbeSelection(scope, rec.size, liveHash, torrentProbeIdentity(next)).matches(
				boundProbeSelection(scope, rec.size, rec.previousHash, torrentProbeIdentity(nzb))) {
				info = g.infoSnapshot()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := m.storePlayingResume(ctx, rec, next, info)
			cancel()
			m.endResumeSave()
			if err != nil {
				m.log.Warn("save renewed add-on target failed", "key", rec.key, "err", err)
				continue
			}
			nzb = next
		}
	}()
}

type playingResumeWrite struct {
	rec  resumeRecord
	nzb  []byte
	info core.MediaInfo
}

func mergePlayingResume(old, next playingResumeWrite) playingResumeWrite {
	oldHash, nextHash := nzbHash(old.nzb), nzbHash(next.nzb)
	if old.rec.order(oldHash).version > next.rec.order(nextHash).version {
		return old
	}
	if !next.rec.supersedes(nextHash, old.rec.order(oldHash)) {
		return old
	}
	if next.rec.previousHash != "" && next.rec.previousHash == oldHash {
		next.rec.mergedPredecessors = append(slices.Clone(old.rec.mergedPredecessors), oldHash)
		next.rec.previousHash = old.rec.previousHash
	}
	return next
}

// The queue owns the selection before attempting the payload reservation.
// Its lifetime ends at the shutdown drain, independently of the source.
func (m *Manager) storePlayingResume(ctx context.Context, rec resumeRecord, nzb []byte, info core.MediaInfo) error {
	if m.playingResumes == nil {
		return m.resume.putWithProbe(ctx, rec, nzb, info.Keyframes, info)
	}
	if !m.playingResumes.Enqueue(resumeKey{rec.userID, rec.key}, playingResumeWrite{rec: rec, nzb: nzb, info: info}) {
		return errors.New("playback: resume queue closed")
	}
	return nil
}

// forgetOtherResume drops a user's remembered release for key when another
// release now serves it. A source without an NZB (an add-on stream, debrid,
// a library file) gets no resume record of its own, so the old record would
// still name the release that served before: a re-request, such as Vela
// restarting a stalled session, reopened that release instead of this one.
// The next prepare resolves afresh. A record of the same release is kept.
func (m *Manager) forgetOtherResume(userID int64, key core.RatingKey, serving string) {
	if live := m.resume.livePoint(userID, key); live != nil && live.Release.ID != serving {
		m.resume.forgetFresh(userID, key)
	}
	m.beginResumeSave()
	go func() {
		defer m.endResumeSave()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		rec, err := m.resume.get(ctx, userID, key)
		if err != nil || rec == nil || rec.releaseID == serving {
			return
		}
		if err := m.resume.delete(ctx, userID, key); err != nil {
			m.log.Warn("forget replaced resume record failed", "key", key, "err", err)
		}
	}()
}

// ResumePoint returns the release that last served (or was prefetched for)
// a user's title, with its NZB; nil when there is none.
func (m *Manager) ResumePoint(ctx context.Context, userID int64, key core.RatingKey) (*ResumePoint, error) {
	return m.resumePoint(ctx, userID, key, true)
}

// resumePoint is ResumePoint. Without payload, a stored point whose payload
// this process already read, verified and matched to the title comes back
// with no NZB and no keyframes (its hash is kept). Reading a stored payload takes a guarded
// ownership transaction, and list and Home views showing in-progress titles'
// tracks did that for every title on every request.
func (m *Manager) resumePoint(ctx context.Context, userID int64, key core.RatingKey, payload bool) (*ResumePoint, error) {
	return m.resumePointForTitle(ctx, userID, key, nil, payload)
}

func (m *Manager) resumeEpisodeTitle(ctx context.Context, key core.RatingKey, known *core.Title, rel core.Release) *core.Title {
	if known != nil {
		return known
	}
	if key.Kind() != core.KindEpisode {
		return nil
	}
	needCatalog := key.Allocated() || (rel.Target != nil && (rel.Target.SeasonSplit ||
		(rel.Target.CanonicalEpisode > 0 && (rel.Target.CanonicalSeason != key.Season() || rel.Target.CanonicalEpisode != key.Episode()))))
	if needCatalog && m.deps.Catalog != nil {
		load := func() (*core.Title, error) {
			if cached, ok := m.deps.Catalog.(interface {
				CachedGet(context.Context, core.RatingKey) (*core.Title, error)
			}); ok {
				return cached.CachedGet(ctx, key)
			}
			if core.LocalResponse(ctx) {
				return nil, core.ErrNotFound
			}
			return m.deps.Catalog.Get(ctx, key)
		}
		var (
			t   *core.Title
			err error
		)
		if reqmemo.Active(ctx) {
			t, err = reqmemo.Do(ctx, fmt.Sprintf("playback:resume-title:%p:%d", m, key), load)
		} else {
			t, err = load()
		}
		if err == nil && t != nil {
			return t
		}
	}
	return &core.Title{Key: key, Type: core.TypeEpisode, Season: key.Season(), Episode: key.Episode()}
}

func (m *Manager) resumePointForTitle(ctx context.Context, userID int64, key core.RatingKey, known *core.Title, payload bool) (*ResumePoint, error) {
	if m.resume == nil {
		return nil, nil
	}
	matchCtx := ctx
	if !payload {
		matchCtx = withSkipSubtitleTitleScan(ctx)
	}
	if live := m.resume.livePoint(userID, key); live != nil {
		if m.releaseBlocked(ctx, live.Release.ID) {
			return nil, nil
		}
		title := m.resumeEpisodeTitle(ctx, key, known, live.Release)
		if title != nil && (!m.releaseMatchesTitle(matchCtx, live.Release, title) || !payloadMatchesTitle(live.NZB, title)) {
			return nil, nil
		}
		if payload {
			if pts, _, err := m.resume.loadIndexWithSource(ctx, userID, key, live.Release.ID, indexBinding(live.payloadHash(), live.Release.SelectedFileScope())); err == nil {
				live.Keyframes = pts
			}
		}
		return live, nil
	}
	rec, err := m.resume.get(ctx, userID, key)
	if err != nil || rec == nil {
		return nil, err
	}
	if m.releaseBlocked(ctx, rec.releaseID) {
		return nil, nil
	}
	title := m.resumeEpisodeTitle(ctx, key, known, rec.release)
	if title != nil && !m.releaseMatchesTitle(matchCtx, rec.release, title) {
		return nil, nil
	}
	if !payload && rec.nzbHash != "" && m.resume.payloadStillChecked(rec.nzbHash, key) {
		return rec.point(nil), nil // the track view reads no keyframes either
	}
	nzb, err := m.resume.readResumeNZB(ctx, rec)
	if err != nil {
		return nil, err
	}
	if title != nil && !payloadMatchesTitle(nzb, title) {
		return nil, nil
	}
	if rec.nzbHash != "" {
		m.resume.notePayloadChecked(rec.nzbHash, key)
	}
	point := rec.point(nzb)
	if payload {
		point.Keyframes, _, err = m.resume.loadIndexWithSource(ctx, userID, key, rec.releaseID, indexBinding(rec.nzbHash, rec.release.SelectedFileScope()))
		if err != nil {
			return nil, err
		}
	}
	return point, nil
}

// Remember stores a resolution for a title the user has not played yet
// (a prefetched next episode) so the eventual Prepare opens the same,
// already warm release. An existing record for the same profile is kept.
func (m *Manager) Remember(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, res *core.Resolution) error {
	if m.resume == nil || user == nil || res == nil || len(res.NZB) == 0 {
		return nil
	}
	prof := m.selectProfile(caps, user, key)
	profile := profileKey(prof)
	// Profiles that do not compare original-language audio keep the
	// previous resume path: no catalogue read, and the language column
	// stays blank.
	current := ""
	if releasepolicy.UsesOriginalAudio(prof.ReleaseRules) {
		lang, err := m.catalogueLanguage(ctx, key)
		if err != nil {
			return err
		}
		current = lang
	}
	rec, err := m.resume.get(ctx, user.ID, key)
	if err != nil {
		return err
	}
	if rec != nil && rec.profile == profile && rememberedOriginalAudioCurrent(prof, rec.originalLanguage, current, rec.release) && offlineSourceFits(rec.release, caps, rec.size, rec.duration) && m.resumeSourceAllowed(rec.release) {
		return nil
	}
	return m.resume.save(ctx, resumeRecord{
		userID:           user.ID,
		key:              key,
		release:          res.Release,
		profile:          profile,
		originalLanguage: current,
		healthVerified:   res.HealthVerified,
		updatedAt:        m.now(),
	}, res.NZB)
}

// ResumeFor is ResumePoint restricted to a record resolved for the quality
// profile this client and user would get, i.e. the release a Prepare from
// that client would open.
func (m *Manager) ResumeFor(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps) (*ResumePoint, error) {
	return m.resumeFor(ctx, user, key, caps, true)
}

// resumeFor is ResumeFor; payload is as for resumePoint.
func (m *Manager) resumeFor(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, payload bool) (*ResumePoint, error) {
	return m.resumeForTitle(ctx, user, key, nil, caps, payload)
}

func (m *Manager) resumeForTitle(ctx context.Context, user *core.User, key core.RatingKey, known *core.Title, caps core.ClientCaps, payload bool) (*ResumePoint, error) {
	if user == nil {
		return nil, nil
	}
	rp, err := m.resumePointForTitle(ctx, user.ID, key, known, payload)
	if err != nil || rp == nil {
		return nil, err
	}
	prof := m.selectProfile(caps, user, key)
	current := ""
	if releasepolicy.UsesOriginalAudio(prof.ReleaseRules) {
		if known != nil {
			current = titleLanguage(known)
		} else {
			lang, err := m.catalogueLanguage(ctx, key)
			if err != nil {
				return nil, nil
			}
			current = lang
		}
	}
	if rp.profileKey != profileKey(prof) || !rememberedOriginalAudioCurrent(prof, rp.originalLanguage, current, rp.Release) || !offlineSourceFits(rp.Release, caps, rp.Size, rp.Duration) || !m.resumeSourceAllowed(rp.Release) {
		return nil, nil
	}
	probe := m.persistedProbeInfoHash(ctx, user.ID, key, rp.Release.ID, rp.payloadHash())
	var info core.MediaInfo
	if probe != nil {
		info = probe.info
	}
	if exceedsRuleHeight(caps.QualityRuleMaxHeight, rp.Release, info) ||
		(probe != nil && caps.Download && !rememberedInfoCodecCurrent(info, caps)) {
		return nil, nil
	}
	rp.Profile = prof.Name // name from the profile object, not the stored column
	return rp, nil
}

func titleLanguage(t *core.Title) string {
	if t == nil {
		return ""
	}
	return strings.TrimSpace(t.Language)
}

func (m *Manager) catalogueLanguage(ctx context.Context, key core.RatingKey) (string, error) {
	if m.deps.Catalog == nil {
		return "", fmt.Errorf("playback: catalogue unavailable: %w", core.ErrNotFound)
	}
	t, err := m.deps.Catalog.Get(ctx, key)
	if err != nil {
		return "", err
	}
	if t == nil {
		return "", fmt.Errorf("playback: title %s: %w", key, core.ErrNotFound)
	}
	return titleLanguage(t), nil
}

// rememberedOriginalAudioCurrent reports whether a remembered release may
// open a new selection. Profiles that do not compare original-language
// audio ignore catalogue language, including a blank column left by
// migration. When they do, a blank language is the pre-migration row and
// is not reused. A known language has to be the one this selection sees,
// and the release has to still satisfy Require and Avoid. Prefer-only rows
// are dropped when that language changed so the new selection can rank
// again. An already open stream is not rewritten. The stored profile
// column stays Name|<16 hex>.
func rememberedOriginalAudioCurrent(profile core.QualityProfile, stored, current string, rel core.Release) bool {
	if !releasepolicy.UsesOriginalAudio(profile.ReleaseRules) {
		return true
	}
	current = strings.TrimSpace(current)
	stored = strings.TrimSpace(stored)
	if stored == "" || stored != current {
		return false
	}
	pol, err := releasepolicy.Compile(profile.ReleaseRules)
	if err != nil {
		return false
	}
	return !pol.Evaluate(rel, releasepolicy.Context{OriginalLanguage: current}).Rejected
}

func offlineSourceFits(rel core.Release, caps core.ClientCaps, size int64, duration time.Duration) bool {
	return !caps.Download || (rememberedCodecCurrent(rel, caps) && sourceFitsBitrate(size, duration, 0, caps.MaxBitrateKbps))
}

func rememberedCodecCurrent(rel core.Release, caps core.ClientCaps) bool {
	if caps.DeferSourceCodecValidation || len(caps.VideoCodecs) == 0 {
		return true
	}
	return rel.Info.VideoCodec == "" || caps.SupportsVideo(rel.Info.VideoCodec) ||
		caps.OriginalSourceVideoCandidate(rel.Info.Container, rel.Info.VideoCodec)
}

func rememberedInfoCodecCurrent(info core.MediaInfo, caps core.ClientCaps) bool {
	if caps.DeferSourceCodecValidation || len(caps.VideoCodecs) == 0 {
		return true
	}
	v := info.Video()
	return v == nil || v.Codec == "" || caps.SupportsVideo(v.Codec)
}

func permanentSourceFailure(err error) bool {
	return errors.Is(err, core.ErrOriginalLost) || errors.Is(err, core.ErrArticleMissing) || errors.Is(err, core.ErrArticleCorrupt) || errors.Is(err, core.ErrReleaseRejected)
}

func truncatedSourceFailure(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func recoverableSourceFailure(err error) bool {
	if permanentSourceFailure(err) || errors.Is(err, core.ErrSourceUnavailable) || truncatedSourceFailure(err) || errors.Is(err, io.ErrNoProgress) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded)
}

func audioExcluded(excluded []core.Release, rel core.Release) bool {
	for _, ex := range excluded {
		if core.SameReleaseContent(ex, rel) {
			return true
		}
	}
	return false
}

func (m *Manager) effectiveResolveUser(ctx context.Context, u core.User) core.User {
	if m.deps.ResolveViewerLanguages != nil {
		return *m.deps.ResolveViewerLanguages(ctx, &u)
	}
	return u
}

// probedAudioAcceptable reports whether a probed release carries
// at least one audio stream in the viewer's wanted language (or an untagged
// audio stream). When every audio stream is explicitly tagged in a non-wanted
// language (e.g. a Spanish/Portuguese ".DUAL" release on an English server),
// openInitial tries the next candidate while keeping the first healthy
// generation as a fallback if no alternate carries the wanted language.
func (m *Manager) probedAudioAcceptable(s *session, profile core.QualityProfile, info core.MediaInfo) bool {
	if s.title == nil || info.Estimated || info.StreamListIncomplete {
		return true
	}
	wanted, original := m.wantedAudioLanguages(s, profile)
	if original {
		langs := releasepolicy.ProbedAudioLanguages(info.Streams)
		return len(langs) == 0 || slices.ContainsFunc(langs, func(lang string) bool {
			return releaseparse.LanguageMatch(lang, wanted[0]) != releaseparse.LanguageNoMatch
		})
	}
	if len(wanted) == 0 {
		return true
	}
	audioCount := 0
	for _, st := range info.Streams {
		if st.Type != "audio" {
			continue
		}
		audioCount++
		lang := strings.ToLower(strings.TrimSpace(st.Language))
		if lang == "" || lang == "und" || lang == "unk" || lang == "mul" || lang == "zxx" {
			return true
		}
		for _, w := range wanted {
			if langtag.BestStreamMatchRank(w, lang, st.Title) > 0 || releaseparse.LanguageMatch(lang, w) != releaseparse.LanguageNoMatch {
				return true
			}
		}
	}
	return audioCount == 0
}

// wantedAudioLanguages is the session's audio preference order. A
// per-language version slot the viewer picked leads it, ahead of the
// profile's and the viewer's general preferences, so playing the
// Italian version defaults to the Italian track of a dual-audio file.
func (m *Manager) wantedAudioLanguages(s *session, profile core.QualityProfile) ([]string, bool) {
	wanted, original := m.baseWantedAudioLanguages(s, profile)
	if lang := core.VersionSlotLanguage(s.prefer); lang != "" {
		out := []string{lang}
		for _, w := range wanted {
			if releaseparse.LanguageMatch(w, lang) == releaseparse.LanguageNoMatch {
				out = append(out, w)
			}
		}
		return out, false
	}
	return wanted, original
}

func (m *Manager) titleOriginalLanguage(t *core.Title) string {
	if t == nil {
		return ""
	}
	orig := strings.TrimSpace(t.Language)
	if orig == "" && t.ShowKey != 0 && m.deps.Catalog != nil {
		if cached, ok := m.deps.Catalog.(interface {
			CachedGet(context.Context, core.RatingKey) (*core.Title, error)
		}); ok {
			if show, err := cached.CachedGet(m.ctx, t.ShowKey); err == nil && show != nil {
				orig = strings.TrimSpace(show.Language)
			}
		}
	}
	return orig
}

func (m *Manager) baseWantedAudioLanguages(s *session, profile core.QualityProfile) ([]string, bool) {
	if s.title == nil {
		return nil, false
	}
	orig := m.titleOriginalLanguage(s.title)
	// The profile's Language (Radarr-style) decides first: Any accepts
	// every probed track, a specific language is the wanted one.
	profileLang := strings.ToLower(strings.TrimSpace(profile.Language))
	if profileLang == core.ProfileLanguageAny {
		return nil, false
	}
	user := m.effectiveResolveUser(m.ctx, s.user)
	userAudio := user.AudioLanguages
	preferOriginal := releasepolicy.PrefersOriginalAudio(profile, &user)
	if preferOriginal && orig != "" {
		return []string{orig}, true
	}
	specificProfileLang := profileLang != "" && profileLang != core.ProfileLanguageOriginal && releaseparse.KnownLanguage(profileLang)
	var wanted []string
	switch {
	case specificProfileLang:
		wanted = append(wanted, profileLang)
		if profile.EffectiveAudioLanguageMode() == core.AudioLanguageModePreferred && len(userAudio) > 0 {
			wanted = append(wanted, userAudio...)
		}
	case len(profile.PreferredLanguages) > 0:
		wanted = append(wanted, profile.PreferredLanguages...)
	case len(userAudio) > 0:
		wanted = append(wanted, userAudio...)
	case preferOriginal:
		// Preferring original language must not fall back to Catalog.Language.
	default:
		if serverLang := strings.TrimSpace(m.config().Catalog.Language); serverLang != "" {
			base, _, _ := strings.Cut(serverLang, "-")
			wanted = append(wanted, base)
		}
	}
	return wanted, false
}

// A size/runtime estimate is sufficient for admission; never publish that
// estimate as a container duration or seek boundary.
func replacementBps(g *generation, duration time.Duration) float64 {
	info := g.infoSnapshot()
	duration = cmp.Or(info.Duration, duration)
	if duration > 0 && g.src.Size() > 0 {
		return float64(g.src.Size()) / duration.Seconds()
	}
	if info.Estimated {
		return 0
	}
	return mediaBps(info, g.src.Size())
}

func (m *Manager) rememberOpenFailure(s *session, r core.Release, err error) {
	if !permanentSourceFailure(err) || m.ownerChoiceCovers(s, r.ID) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.openFailures == nil {
		m.openFailures = make(map[core.RatingKey]map[string]bool)
	}
	if len(m.openFailures) >= 256 && m.openFailures[s.ident.key] == nil {
		clear(m.openFailures)
	}
	if m.openFailures[s.ident.key] == nil {
		m.openFailures[s.ident.key] = map[string]bool{}
	}
	if len(m.openFailures[s.ident.key]) < 256 {
		m.openFailures[s.ident.key][r.ID] = true
	}
}

// localPayloadMatchesRelease reports whether nzb is a native ETHER-LOCAL/1
// payload pointing at rel's exact local-file GUID and release ID. Pre-0.4
// arrRef payloads and .strm payloads return false so openGeneration refreshes
// them via FetchNZB.
func localPayloadMatchesRelease(nzb []byte, rel core.Release) bool {
	const magic = "ETHER-LOCAL/1\n"
	if !bytes.HasPrefix(nzb, []byte(magic)) {
		return false
	}
	var p struct {
		LocalRef  string `json:"localRef"`
		ReleaseID string `json:"releaseId"`
	}
	if err := json.Unmarshal(nzb[len(magic):], &p); err != nil {
		return false
	}
	return p.LocalRef != "" && p.LocalRef == rel.GUID && p.ReleaseID == rel.ID
}
