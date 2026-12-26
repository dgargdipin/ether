package playback

import (
	"context"
	"fmt"
	"math"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// namesakeRuntimeTolerance is the allowed difference between a probed file
// and the catalogue runtime: the larger of these two bounds.
const (
	namesakeRuntimeSlack      = 8 * time.Minute
	namesakeRuntimeSlackRatio = 0.12
)

// NamesakeCatalog, implemented by the catalogue, reports whether another
// catalogue title namesakes key. The answer is an on-demand indexed lookup;
// playback caches it briefly so a title's reselection does not repeat it.
type NamesakeCatalog interface {
	Namesakes(ctx context.Context, key core.RatingKey) (bool, error)
}

// RuntimeUpdater, implemented by the catalogue, persists a consensus probed
// runtime back onto catalog_titles when upstream metadata is wrong.
type RuntimeUpdater interface {
	UpdateRuntime(ctx context.Context, key core.RatingKey, runtime time.Duration) error
}

const maxProbedRuntimes = 4096

const (
	maxNamesakes = 4096
	namesakeTTL  = 5 * time.Minute
)

type namesakeAnswer struct {
	match bool
	at    time.Time
}

type probedRuntime struct {
	duration         time.Duration
	releaseConsensus bool
}

func (m *Manager) probedRuntimeLookup(key core.RatingKey) (probedRuntime, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	runtime, ok := m.probedRuntimes[key]
	return runtime, ok
}

func (m *Manager) titleWithEffectiveRuntime(t *core.Title) *core.Title {
	if t == nil || t.KindLevel != "" || t.Key == 0 {
		return t
	}
	runtime, ok := m.probedRuntimeLookup(t.Key)
	if !ok || runtime.duration <= 0 || runtime.duration == t.Runtime {
		return t
	}
	cp := *t
	cp.Runtime = runtime.duration
	return &cp
}

func (m *Manager) recordConsensusRuntime(ctx context.Context, t *core.Title, d time.Duration, releaseConsensus bool) {
	if t == nil || t.KindLevel != "" || t.Key == 0 || d <= 0 || runtimeVerdictsReadOnly(ctx) {
		return
	}
	rounded := d.Round(time.Second)
	if rounded <= 0 {
		return
	}
	m.mu.Lock()
	if m.probedRuntimes == nil {
		m.probedRuntimes = make(map[core.RatingKey]probedRuntime)
	}
	if len(m.probedRuntimes) >= maxProbedRuntimes {
		clear(m.probedRuntimes)
	}
	m.probedRuntimes[t.Key] = probedRuntime{duration: rounded, releaseConsensus: releaseConsensus}
	m.mu.Unlock()
	if t.Type == core.TypeEpisode {
		m.observeEpisodeRuntime(t, rounded)
	}
	key := t.Key
	write := func(ctx context.Context) error {
		if releaseConsensus {
			if updater, ok := m.deps.Catalog.(interface {
				UpdateReleaseConsensusRuntime(context.Context, core.RatingKey, time.Duration) error
			}); ok {
				if err := updater.UpdateReleaseConsensusRuntime(ctx, key, rounded); err != nil {
					return err
				}
			} else if updater, ok := m.deps.Catalog.(RuntimeUpdater); ok {
				if err := updater.UpdateRuntime(ctx, key, rounded); err != nil {
					return err
				}
			}
			if resolver, ok := m.deps.Resolver.(interface {
				ClearConsensusRuntimeRejections(context.Context, core.RatingKey, func(time.Duration) bool) error
			}); ok {
				return resolver.ClearConsensusRuntimeRejections(ctx, key, func(actual time.Duration) bool {
					return durationsAgree(actual, rounded)
				})
			}
		} else if updater, ok := m.deps.Catalog.(RuntimeUpdater); ok {
			return updater.UpdateRuntime(ctx, key, rounded)
		}
		return nil
	}
	if m.playbackWrites != nil {
		m.playbackWrites.Enqueue("runtime/"+key.String(), write)
	} else if err := write(ctx); err != nil {
		m.log.Debug("update consensus runtime failed", "key", key, "runtime", rounded, "err", err)
	}
}

func (m *Manager) rejectRuntimeRelease(ctx context.Context, s *session, release core.Release) error {
	if runtimeVerdictsReadOnly(ctx) {
		return nil
	}
	title := s.title
	write := func(ctx context.Context) error {
		if corrected, ok := m.probedRuntimeLookup(title.Key); ok && corrected.releaseConsensus &&
			durationsAgree(release.RuntimeRejectionDuration, corrected.duration) {
			return nil
		}
		if reject, ok := m.deps.Resolver.(interface {
			RejectRuntimeRelease(context.Context, *core.Title, core.Release) error
		}); ok {
			return reject.RejectRuntimeRelease(ctx, title, release)
		}
		return m.RejectRelease(ctx, title.Key, release)
	}
	if m.playbackWrites == nil {
		return write(ctx)
	}
	m.playbackWrites.Enqueue("rejection/"+title.Key.String()+"/"+release.ID, write)
	return nil
}

// namesakeRequest reports whether t is one of two namesake catalogue titles.
// Plugin kind projections (KindLevel set) are not catalogue titles and are
// never gated.
func (m *Manager) namesakeRequest(ctx context.Context, t *core.Title) bool {
	if t == nil || t.KindLevel != "" || t.Key == 0 {
		return false
	}
	cat, ok := m.deps.Catalog.(NamesakeCatalog)
	if !ok {
		return false
	}
	if ans, ok := m.namesakeLookup(t.Key); ok {
		return ans
	}
	ans, err := cat.Namesakes(ctx, t.Key)
	if err != nil {
		m.log.Debug("namesake lookup failed", "key", t.Key, "err", err)
		return false
	}
	m.rememberNamesake(t.Key, ans)
	return ans
}

// namesakeLookup returns a cached answer for key, if the manager holds one.
func (m *Manager) namesakeLookup(key core.RatingKey) (bool, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.namesake == nil {
		return false, false
	}
	ans, ok := m.namesake.Get(key)
	if ok && m.now().Sub(ans.at) >= namesakeTTL {
		m.namesake.Remove(key)
		return false, false
	}
	return ans.match, ok
}

// rememberNamesake caches a namesake answer for key.
func (m *Manager) rememberNamesake(key core.RatingKey, ans bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.namesake == nil {
		m.namesake = lru.New(lru.Options[core.RatingKey, namesakeAnswer]{MaxEntries: maxNamesakes})
	}
	m.namesake.Add(key, namesakeAnswer{match: ans, at: m.now()})
}

// namesakeTitleConflict reports whether r's reported identifiers name a
// different catalogue title than t. Only explicit identifier conflicts count;
// missing identifiers carry no evidence.
func namesakeTitleConflict(t *core.Title, r core.Release) bool {
	if t == nil || t.IDs == (core.IDs{}) || r.TitleIDs == (core.IDs{}) {
		return false
	}
	_, conflict := releaseparse.CompareTitleIDs(r.TitleIDs, t.IDs)
	return conflict
}

// namesakeDurationMismatch reports whether a probed duration contradicts the
// catalogue runtime by more than the tolerance.
func namesakeDurationMismatch(runtime, probed time.Duration) bool {
	if runtime <= 0 || probed <= 0 {
		return false
	}
	allow := math.Max(namesakeRuntimeSlack.Seconds(), namesakeRuntimeSlackRatio*runtime.Seconds())
	return math.Abs(probed.Seconds()-runtime.Seconds()) > allow
}

// releaseNamesakeRejected gates a candidate for an ambiguous (namesake)
// request: a release whose reported identifiers name the other title is
// rejected before opening. Unambiguous titles are never gated.
func (m *Manager) releaseNamesakeRejected(ctx context.Context, s *session, r core.Release) bool {
	if s.title == nil || !m.namesakeRequest(ctx, s.title) {
		return false
	}
	return namesakeTitleConflict(s.title, r)
}

// expectedReleaseRuntime scales the catalogue hint only for a file explicitly
// named as multiple episodes.
func expectedReleaseRuntime(t *core.Title, r core.Release, filename string) time.Duration {
	expected := t.Runtime
	if t.Type == core.TypeEpisode {
		expected *= time.Duration(max(1, len(fileEpisodes(filename, r.Name))))
	}
	return expected
}

// implicitDoubleEpisode reports the runtime shape that might be either an
// unmarked pair of catalogue episodes or a single broadcast slot.
func implicitDoubleEpisode(t *core.Title, r core.Release, filename string, probed time.Duration) bool {
	return t != nil && t.Type == core.TypeEpisode && t.KindLevel == "" &&
		t.Runtime > 0 && probed > t.Runtime && !r.GrantedLocalFile() &&
		expectedReleaseRuntime(t, r, filename) == t.Runtime &&
		math.Abs(float64(probed-2*t.Runtime)) <= math.Max(float64(2*time.Minute), float64(t.Runtime)*0.10)
}

func (m *Manager) runtimeReleaseAllowed(ctx context.Context, key core.RatingKey, releaseID string) bool {
	resolver, ok := m.deps.Resolver.(interface {
		RuntimeReleaseAllowed(context.Context, core.RatingKey, string) bool
	})
	return ok && resolver.RuntimeReleaseAllowed(ctx, key, releaseID)
}

func (m *Manager) broadcastSlotMismatch(ctx context.Context, t *core.Title, res *core.Resolution, filename string) bool {
	filename = strings.TrimSuffix(filename, path.Ext(filename))
	for _, title := range []string{t.Title, t.OriginalTitle, t.EnglishTitle} {
		if title != "" && (releaseparse.EpisodeTitleEvidence(res.Release.Name, title) ||
			releaseparse.EpisodeTitleEvidence(filename, title)) {
			return false
		}
	}
	resolver, ok := m.deps.Resolver.(interface {
		HighestKnownSeasonReleaseEpisode(*core.Title, *core.Resolution) int
	})
	if !ok {
		return false
	}
	highest := resolver.HighestKnownSeasonReleaseEpisode(t, res)
	if highest <= 0 {
		return false
	}
	catalog, ok := m.deps.Catalog.(interface {
		StoredSeasonEpisodeCount(context.Context, *core.Title) (int, error)
	})
	if !ok {
		return false
	}
	count, err := catalog.StoredSeasonEpisodeCount(ctx, t)
	return err == nil && count >= 4 && int64(highest)*100 <= int64(count)*55
}

// movieRuntimeVariesByEdition identifies cuts whose duration can legitimately
// exceed the catalogue's single runtime.
func movieRuntimeVariesByEdition(r core.Release) bool {
	edition := r.Info.Edition
	if edition == "" {
		edition = releaseparse.Parse(r.Name).Edition
	}
	switch releaseparse.VersionEditionLabel(edition) {
	case "Extended", "Director's Cut", "Final Cut", "Ultimate Edition", "Special Edition",
		"Uncut", "Unrated", "IMAX", "International Cut", "European Cut", "American Cut", "Assembly Cut", "Workprint":
		return true
	default:
		return false
	}
}

const minimumRuntimeSlack = 8 * time.Minute

func minimumMovieRuntime(expected time.Duration) time.Duration {
	return expected - max(minimumRuntimeSlack, expected*30/100)
}

func releaseRuntimeMismatch(t *core.Title, r core.Release, filename string, probed time.Duration, slotMismatch bool) bool {
	if slotMismatch {
		return true
	}
	if t == nil || t.KindLevel != "" || t.Runtime <= 0 || probed <= 0 || r.GrantedLocalFile() {
		return false
	}
	expected := expectedReleaseRuntime(t, r, filename)
	if t.Type == core.TypeEpisode {
		if probed < expected/2 {
			return true
		}
		if !namesakeTitleConflict(t, r) && implicitDoubleEpisode(t, r, filename, probed) {
			return false
		}
	}
	if t.Type == core.TypeMovie {
		// A markedly short file can be the wrong movie even when its name
		// promises an extended cut. A longer named cut has no catalogue
		// upper bound because the catalogue gives only one runtime.
		if probed < minimumMovieRuntime(expected) {
			return true
		}
		if movieRuntimeVariesByEdition(r) {
			return false
		}
	}
	slack := math.Max(minimumRuntimeSlack.Seconds(), 0.35*expected.Seconds())
	return math.Abs(probed.Seconds()-expected.Seconds()) > slack
}

type episodeRuntimeObservation struct {
	show     core.RatingKey
	season   int
	duration time.Duration
}

func (m *Manager) siblingEpisodeRuntime(t *core.Title, probed time.Duration) bool {
	show := t.EpisodeShowKey()
	if show == 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	matches := 0
	for key, obs := range m.episodeRuntimes {
		if key != t.Key && obs.show == show && obs.season == t.Season &&
			math.Abs(float64(obs.duration-probed)) <= 0.12*float64(probed) {
			matches++
			if matches == 2 {
				return true
			}
		}
	}
	return false
}

func (m *Manager) observeEpisodeRuntime(t *core.Title, probed time.Duration) {
	show := t.EpisodeShowKey()
	if show == 0 || t.Key == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.episodeRuntimes == nil || len(m.episodeRuntimes) >= maxProbedRuntimes {
		m.episodeRuntimes = make(map[core.RatingKey]episodeRuntimeObservation)
	}
	m.episodeRuntimes[t.Key] = episodeRuntimeObservation{show, t.Season, probed}
}

func fileEpisodes(filename, releaseName string) []int {
	episodes := releaseparse.Parse(filename).Episodes
	if len(episodes) == 0 {
		episodes = releaseparse.Parse(releaseName).Episodes
	}
	return episodes
}

// segmentStart is where the requested episode begins inside a combined
// multi-episode file: for the second episode of an "S01E01-E02" file it is
// one segment in, so a server-started stream starts at that episode rather
// than replaying the first. The segment length is the probed file duration
// divided by the episodes the file names (broadcast segments run equal),
// falling back to the catalogue runtime before a probe. It is zero when
// the file holds only the requested episode, when the requested episode is
// the first it names, or when it does not name the requested episode at
// all — acceptance of such a release is the resolver's decision, never
// widened here. A season pack's name says nothing about the selected file,
// so in a pack only the file's own name counts.
func segmentStart(t *core.Title, r core.Release, src core.MediaSource, probed time.Duration) time.Duration {
	if t == nil || t.KindLevel != "" || t.Type != core.TypeEpisode {
		return 0
	}
	var episodes []int
	if src != nil {
		episodes = releaseparse.Parse(src.Name()).Episodes
	}
	if len(episodes) == 0 && !r.Info.FullSeason {
		episodes = r.Info.Episodes
		if len(episodes) < 2 {
			episodes = releaseparse.Parse(r.Name).Episodes
		}
	}
	if len(episodes) < 2 {
		return 0
	}
	want := t.Episode
	if r.Target != nil && r.Target.Episode > 0 {
		want = r.Target.Episode
	}
	idx := slices.Index(episodes, want)
	if idx <= 0 {
		return 0
	}
	segment := t.Runtime
	if probed > 0 {
		segment = probed / time.Duration(len(episodes))
	}
	if segment <= 0 {
		return 0
	}
	start := time.Duration(idx) * segment
	if probed > 0 && start >= probed {
		return 0
	}
	return start
}

// errRuntimeMismatchDeferred wraps core.ErrReleaseRejected when a runtime
// mismatch is held back from resolver_rejected and openFailures until either
// a catalogue-matching release succeeds or cross-candidate consensus decides
// whether the catalogue runtime itself is wrong.
var errRuntimeMismatchDeferred = fmt.Errorf("runtime mismatch deferred: %w", core.ErrReleaseRejected)

type runtimeMismatchError struct {
	reason string
	cause  error
}

func (e *runtimeMismatchError) Error() string { return e.reason }
func (e *runtimeMismatchError) Unwrap() error { return e.cause }

func runtimeMismatchReason(actual, expected time.Duration) string {
	return fmt.Sprintf("Runtime %d min doesn’t match the expected %d min", actual.Round(time.Minute)/time.Minute, expected.Round(time.Minute)/time.Minute)
}

type runtimeDecision int

const (
	runtimeRejectImmediate runtimeDecision = iota
	runtimeDefer
	runtimeHoldFallback
	runtimeAcceptLive
)

type runtimeVote struct {
	release  core.Release
	duration time.Duration
}

type runtimePending struct {
	release       core.Release
	duration      time.Duration
	requiresThree bool
}

// runtimeTracker gathers probed durations across independent candidate
// releases for one Play or warm-up attempt. When upstream metadata (e.g.
// TMDB) reports a wrong runtime, independent releases that all agree on the
// true duration override the stale catalogue runtime instead of being
// permanently rejected one by one.
type runtimeTracker struct {
	closed       bool
	mu           sync.Mutex
	usable       func(*generation, *core.Resolution) bool
	votes        []runtimeVote
	pending      []runtimePending
	matched      bool
	consensus    bool
	consensusDur time.Duration
	fallbackGen  *generation
	fallbackRes  *core.Resolution
	fallbackDur  time.Duration
	// preferred is the owner's preferred release the Play tried, and
	// onRejected reports its final runtime rejection to the pin. Only a
	// Play sets onRejected; a warm-up reports nothing.
	preferred  string
	onRejected func(core.Release)
}

type runtimeTrackerKey struct{}
type runtimeVerdictsReadOnlyKey struct{}

func runtimeVerdictsReadOnly(ctx context.Context) bool {
	readOnly, _ := ctx.Value(runtimeVerdictsReadOnlyKey{}).(bool)
	return readOnly || core.LocalResponse(ctx)
}

func newRuntimeTracker(usable func(*generation, *core.Resolution) bool) *runtimeTracker {
	return &runtimeTracker{usable: usable}
}

func withRuntimeTracker(ctx context.Context, rt *runtimeTracker) context.Context {
	if rt == nil {
		return ctx
	}
	return context.WithValue(ctx, runtimeTrackerKey{}, rt)
}

func runtimeTrackerFrom(ctx context.Context) *runtimeTracker {
	rt, _ := ctx.Value(runtimeTrackerKey{}).(*runtimeTracker)
	return rt
}

// durationsAgree reports whether two probed media durations represent the same
// cut (covering small encode differences and 24fps/25fps PAL speedup while
// separating genuinely distinct films or episodes).
func durationsAgree(a, b time.Duration) bool {
	if a <= 0 || b <= 0 {
		return false
	}
	hi := math.Max(a.Seconds(), b.Seconds())
	allow := math.Max((3 * time.Minute).Seconds(), 0.05*hi)
	return math.Abs(a.Seconds()-b.Seconds()) <= allow
}

// runtimeConsensusEligible guards against trailers, samples, multi-episode
// files, or full-season rips ever forming a consensus runtime.
func runtimeConsensusEligible(t *core.Title, r core.Release, filename string, probed time.Duration) bool {
	if t == nil || t.KindLevel != "" || t.Key == 0 || t.Runtime <= 0 || probed <= 0 {
		return false
	}
	if namesakeTitleConflict(t, r) {
		return false
	}
	if t.Type == core.TypeEpisode && !episodeRuntimeCandidate(r, filename) {
		return false
	}
	minDur := max(5*time.Minute, time.Duration(0.40*float64(t.Runtime)))
	if t.Type == core.TypeEpisode {
		legacyFloor := max(minDur, t.Runtime/2)
		// Newly eligible short cuts must be at least 15 minutes and 35%
		// of the catalogue length to keep partial files out. Preserve
		// the existing floor for programmes already eligible below 15 min.
		shortFloor := max(15*time.Minute, time.Duration(0.35*float64(t.Runtime)))
		minDur = min(legacyFloor, shortFloor)
	}
	if t.Type == core.TypeMovie {
		// A severely short movie cannot become a fallback by consensus.
		minDur = max(minDur, minimumMovieRuntime(t.Runtime))
	}
	if probed < minDur || probed > 3*t.Runtime {
		return false
	}
	return true
}

func episodeRuntimeCandidate(r core.Release, filename string) bool {
	file, release := releaseparse.Parse(filename), releaseparse.Parse(r.Name)
	fileKind, releaseKind := nzb.Classify(filename), nzb.Classify(r.Name)
	return !r.GrantedLocalFile() && !file.FullSeason && !release.FullSeason && !r.Info.FullSeason &&
		!fileKind.Sample && !releaseKind.Sample && !fileKind.Extra && !releaseKind.Extra &&
		len(file.Episodes) <= 1 && len(release.Episodes) <= 1 && len(r.Info.Episodes) <= 1 &&
		len(file.AbsoluteEpisodes) <= 1 && len(release.AbsoluteEpisodes) <= 1 && len(r.Info.AbsoluteEpisodes) <= 1
}

// An individually named episode can confirm the expected runtime even if the
// surrounding pack is ineligible to vote for a different runtime.
func episodeRuntimeMatchInPack(t *core.Title, r core.Release, filename string) bool {
	if t.KindLevel != "" || r.GrantedLocalFile() || namesakeTitleConflict(t, r) {
		return false
	}
	file := releaseparse.Parse(filename)
	fileKind, releaseKind := nzb.Classify(filename), nzb.Classify(r.Name)
	if file.FullSeason || len(file.Episodes) != 1 || len(file.AbsoluteEpisodes) > 1 ||
		fileKind.Sample || fileKind.Extra || releaseKind.Sample || releaseKind.Extra {
		return false
	}
	want := t.Episode
	if r.Target != nil && r.Target.Episode > 0 {
		want = r.Target.Episode
	}
	return file.Episodes[0] == want
}

// Treat small encode differences around the half-length boundary alike.
func shortEpisodeRuntime(t *core.Title, probed time.Duration) bool {
	return t.Type == core.TypeEpisode && (probed <= t.Runtime/2 || durationsAgree(probed, t.Runtime/2))
}

// Recheck old short-cut verdicts on the probe path. The original file still
// has to pass all identity, pack and sample checks before it can vote.
func withEpisodeRuntimeReprobe(ctx context.Context, t *core.Title) context.Context {
	if t == nil || t.Type != core.TypeEpisode || t.Runtime <= 0 {
		return ctx
	}
	return core.WithRuntimeReprobe(ctx, t.Key, func(r core.Release) bool {
		actual, expected := r.RejectedRuntime()
		if actual <= 0 || actual >= expected || !runtimeConsensusEligible(t, r, "", actual) {
			return false
		}
		// Retry legacy half-length verdicts, including records whose length
		// already agrees with a subsequently corrected catalogue runtime.
		return actual <= expected/2 || durationsAgree(actual, expected/2) || durationsAgree(actual, t.Runtime)
	})
}

// sameRuntimeRelease reports whether two releases are reposts/mirrors of the
// same upload, so reposts of one wrong file cannot manufacture consensus.
func sameRuntimeRelease(a, b core.Release) bool {
	if a.ID != "" && a.ID == b.ID {
		return true
	}
	if a.SourceHash != "" && a.SourceHash == b.SourceHash {
		return true
	}
	if a.InfoHash != "" && strings.EqualFold(a.InfoHash, b.InfoHash) {
		return true
	}
	if a.GUID != "" && a.GUID == b.GUID && a.Indexer != "" && a.Indexer == b.Indexer {
		return true
	}
	an := strings.Join(releaseparse.Tokens(a.Name), "")
	bn := strings.Join(releaseparse.Tokens(b.Name), "")
	return an != "" && an == bn
}

func (rt *runtimeTracker) hasVoteLocked(r core.Release) bool {
	for _, v := range rt.votes {
		if sameRuntimeRelease(v.release, r) {
			return true
		}
	}
	return false
}

func (rt *runtimeTracker) clusterLocked(target time.Duration) (agree int, median time.Duration) {
	var durs []time.Duration
	for _, v := range rt.votes {
		if durationsAgree(v.duration, target) {
			durs = append(durs, v.duration)
		}
	}
	if len(durs) == 0 {
		return 0, 0
	}
	slices.Sort(durs)
	return len(durs), durs[len(durs)/2].Round(time.Second)
}

func (rt *runtimeTracker) observeMatch() {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	// A matching probe vetoes an override even when a mirror of the same
	// release previously produced a different probe.
	rt.matched = true
}

func (rt *runtimeTracker) observeMismatch(r core.Release, probed time.Duration, eligible, requiresThree bool) (runtimeDecision, time.Duration, []core.Release) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if !eligible {
		return runtimeRejectImmediate, 0, nil
	}
	if rt.consensus && !rt.matched && durationsAgree(rt.consensusDur, probed) {
		return runtimeAcceptLive, rt.consensusDur, nil
	}
	seenPending := false
	for _, p := range rt.pending {
		if p.release.ID == r.ID && r.ID != "" {
			seenPending = true
			break
		}
	}
	if !seenPending {
		rt.pending = append(rt.pending, runtimePending{release: r, duration: probed, requiresThree: requiresThree})
	}
	if !rt.hasVoteLocked(r) {
		rt.votes = append(rt.votes, runtimeVote{release: r, duration: probed})
	}
	agree, med := rt.clusterLocked(probed)
	total := len(rt.votes)
	if !rt.matched && agree >= 3 && agree*2 > total {
		rt.consensus = true
		rt.consensusDur = med
		var disagree []core.Release
		for _, p := range rt.pending {
			if !durationsAgree(med, p.duration) {
				p.release.RuntimeRejection = runtimeMismatchReason(p.duration, med)
				disagree = append(disagree, p.release)
			}
		}
		rt.pending = nil
		return runtimeAcceptLive, med, disagree
	}
	if !rt.matched && agree >= 2 && agree*2 > total && rt.fallbackGen == nil && !rt.clusterRequiresThreeLocked(probed) {
		return runtimeHoldFallback, med, nil
	}
	return runtimeDefer, 0, nil
}

func (rt *runtimeTracker) agreedRuntime() time.Duration {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.matched {
		return 0
	}
	return rt.consensusDur
}

func (rt *runtimeTracker) clusterRequiresThreeLocked(target time.Duration) bool {
	for _, p := range rt.pending {
		if p.requiresThree && durationsAgree(target, p.duration) {
			return true
		}
	}
	return false
}

func (rt *runtimeTracker) tryStashFallback(g *generation, res *core.Resolution, probed time.Duration) bool {
	if rt.usable != nil && !rt.usable(g, res) {
		return false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.closed || rt.fallbackGen != nil || rt.matched || rt.consensus {
		return false
	}
	rt.fallbackGen = g
	rt.fallbackRes = res
	rt.fallbackDur = probed
	return true
}

func (rt *runtimeTracker) takeFallback() (*generation, *core.Resolution, time.Duration, []core.Release, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.fallbackGen == nil || rt.matched {
		return nil, nil, 0, nil, false
	}
	agree, med := rt.clusterLocked(rt.fallbackDur)
	if agree < 2 || agree*2 <= len(rt.votes) || (agree < 3 && rt.clusterRequiresThreeLocked(rt.fallbackDur)) {
		return nil, nil, 0, nil, false
	}
	rt.consensus = true
	rt.consensusDur = med
	var disagree []core.Release
	for _, p := range rt.pending {
		if !durationsAgree(med, p.duration) {
			p.release.RuntimeRejection = runtimeMismatchReason(p.duration, med)
			disagree = append(disagree, p.release)
		}
	}
	rt.pending = nil
	g, res := rt.fallbackGen, rt.fallbackRes
	rt.fallbackGen, rt.fallbackRes = nil, nil
	return g, res, med, disagree, true
}

func (rt *runtimeTracker) commitPendingRejections(ctx context.Context, m *Manager, s *session) {
	if s == nil || s.title == nil {
		return
	}
	rt.mu.Lock()
	pending := rt.pending
	consensus := rt.consensus
	consensusDur := rt.consensusDur
	matched := rt.matched
	rt.pending = nil
	rt.mu.Unlock()
	// Keep the existing temporary deferral for other episode runtime
	// mismatches. An uncorroborated short cut retains its rejection.
	for _, p := range pending {
		if s.title.Type == core.TypeEpisode && !matched && !consensus && !p.requiresThree {
			continue
		}
		if consensus && durationsAgree(consensusDur, p.duration) {
			continue
		}
		if err := m.rejectRuntimeRelease(ctx, s, p.release); err != nil {
			m.log.Debug("persist runtime rejection failed", "key", s.title.Key, "release", p.release.ID, "err", err)
		}
		rt.rejected(p.release)
	}
}

// tryingPreferred notes that the Play opens id, the preferred release its
// resolution selected.
func (rt *runtimeTracker) tryingPreferred(id string) {
	rt.mu.Lock()
	rt.preferred = id
	rt.mu.Unlock()
}

// rejected reports r, now rejected for the title, when it is the preferred
// release the Play tried.
func (rt *runtimeTracker) rejected(r core.Release) {
	rt.mu.Lock()
	report := rt.onRejected != nil && r.ID != "" && r.ID == rt.preferred
	rt.mu.Unlock()
	if report {
		rt.onRejected(r)
	}
}

func (rt *runtimeTracker) close(m *Manager) {
	rt.mu.Lock()
	rt.closed = true
	g := rt.fallbackGen
	rt.fallbackGen = nil
	rt.fallbackRes = nil
	rt.mu.Unlock()
	if g != nil {
		m.dropGeneration(g)
	}
}
