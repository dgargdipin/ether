package playback

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
)

type warmOpenOwnerKey struct{}
type warmOpenWinnerKey struct{}
type warmPlayRaceKey struct{}
type localSourceRecheckKey struct{}

const (
	warmRacePending uint32 = iota
	warmRaceWarm
	warmRacePlay
)

type warmPlayRace struct {
	id         identity
	entry      *warmEntry
	resolution *core.Resolution
	viewer     core.User
	published  bool
	winner     atomic.Uint32
}

func warmRaceFrom(ctx context.Context) *warmPlayRace {
	race, _ := ctx.Value(warmPlayRaceKey{}).(*warmPlayRace)
	return race
}

func isWarmPlay(ctx context.Context) bool {
	return core.ExplicitPlay(ctx) || core.IsPlaybackDelivery(ctx)
}

// selectInitial joins a compatible Jellyfin detail warm during discovery.
// Once a candidate is known, Play can open it while the warm open is pending.
// Other warm races continue to give Play its own selection immediately.
func (m *Manager) selectInitial(ctx context.Context, s *session, profile core.QualityProfile, admit func(*generation) error) (selected *generation, err error) {
	if boundedStartup(ctx, s.caps) && !core.IsBackgroundCheck(ctx) && !core.IsUnattendedSearch(ctx) &&
		!core.PrerollPreparation(ctx) && core.IndexerPurpose(ctx) != core.IndexerPurposeDetail && !core.IsSpeculative(ctx) {
		ctx = withPlayHealthBudget(ctx)
	}
	defer func() {
		if err == nil || errors.Is(err, core.ErrNoCopyFound) {
			return
		}
		s.mu.Lock()
		binding := s.binding
		s.mu.Unlock()
		if binding == core.SourceBindingExplicit || !(isAutoVersionSelector(s.prefer) || s.ident.automaticVersion || binding == core.SourceBindingAuto || binding == core.SourceBindingRemembered) {
			return
		}
		cause := err
		var picked *core.PickedVersionError
		if errors.As(err, &picked) && picked.Cause != nil {
			cause = picked.Cause
		}
		if errors.Is(cause, core.ErrNoCopyFound) {
			err = cause
		} else if errors.Is(cause, core.ErrWrongContent) && !errors.Is(cause, core.ErrTrackNotInRelease) {
			err = core.ErrNoCopyFound
		}
	}()
	if s.trials != nil {
		ctx = s.trials.Context(ctx)
		defer func() {
			if selected != nil {
				s.trials.RejectAlternates(selected.res.NZB, selected.src)
			}
		}()
	}
	if !isWarmPlay(ctx) || core.CachedIndexerSearch(ctx) || core.IndexerPurpose(ctx) == core.IndexerPurposeDetail ||
		core.IsUnattendedSearch(ctx) || core.PrerollPreparation(ctx) ||
		s.caps.BroadcastReadyRelease != "" || s.offer.SameTier || !isAutoVersionSelector(s.prefer) {
		return m.selectInitialSource(ctx, s, profile, admit)
	}
	// Pending warms can win before ordinary source ranking. Let the
	// resolver admit local files first when the viewer can reach one.
	if !s.exact && m.mayHaveLocalFile(ctx, core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user}) {
		ctx = context.WithValue(ctx, localSourceRecheckKey{}, true)
		return m.selectInitialSource(ctx, s, profile, admit)
	}
	race := m.claimPendingWarm(ctx, s, profile)
	if race == nil {
		return m.selectInitialSource(ctx, s, profile, admit)
	}
	if race.published {
		// The joined preparation completed while Play was waiting. Keep its
		// probe and open it under Play's admission rules.
		ctx = context.WithValue(ctx, warmOpenWinnerKey{}, (*sharedSource)(nil))
		return m.selectInitialSource(ctx, s, profile, admit)
	}

	id, entry := race.id, race.entry
	cold, cancelCold := context.WithCancel(context.WithValue(ctx, warmPlayRaceKey{}, race))
	defer cancelCold()
	defer func() {
		m.finishWarmRace(id, entry, selected != nil && race.winner.Load() == warmRacePlay)
	}()
	original := m.titleOriginalLanguage(s.title)
	warmReady := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.warm[id] == entry && !entry.detailOnly && (entry.openingProven() || entry.probe != nil) &&
			warmAcceptable(entry, profile, s.caps, original)
	}
	go func() {
		select {
		case <-cold.Done():
			return
		case <-entry.done:
		}
		if warmReady() && race.winner.CompareAndSwap(warmRacePending, warmRaceWarm) {
			cancelCold()
		}
	}()

	g, err := m.selectInitialSource(cold, s, profile, admit)
	race.winner.CompareAndSwap(warmRacePending, warmRacePlay)
	if g == nil && ctx.Err() == nil && (race.winner.Load() == warmRaceWarm || warmReady()) {
		race.winner.Store(warmRaceWarm)
		m.mu.Lock()
		source := entry.activeSource
		m.mu.Unlock()
		ctx = context.WithValue(ctx, warmOpenWinnerKey{}, source)
		return m.selectInitialSource(ctx, s, profile, admit)
	}
	return g, err
}

func (m *Manager) claimPendingWarm(ctx context.Context, s *session, profile core.QualityProfile) *warmPlayRace {
	id := identity{userID: s.ident.userID, clientID: s.ident.clientID, key: s.ident.key, surface: s.ident.surface}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.warm[id]
	if entry == nil || !now.Before(entry.expires) {
		id, entry = m.compatibleWarmLocked(id, profile, s.caps, now, true)
	}
	// A matching play-time probe already owns foreground selection.
	// selectInitialSource waits for it through takeWarmResolution.
	if entry == nil || entry.plexTap || (entry.playProbe && !entry.nextEpisode) || !warmSelectionMatches(entry, profile, s.caps) {
		return nil
	}
	joined := false
waitForCandidate:
	for entry.openingUpdate != nil && (entry.opening == nil || entry.probing) && m.warm[id] == entry && ctx.Err() == nil {
		select {
		case <-entry.done:
			break waitForCandidate
		default:
		}
		// Join discovery or a probe already in progress. A pending open
		// with a known candidate can still be taken over by Play.
		changed := entry.openingUpdate
		m.mu.Unlock()
		select {
		case <-changed:
		case <-entry.done:
		case <-ctx.Done():
		}
		m.mu.Lock()
		joined = true
	}
	if m.warm[id] != entry || ctx.Err() != nil {
		return nil
	}
	select {
	case <-entry.done:
		if joined && !entry.detailOnly && entry.probe != nil {
			return &warmPlayRace{published: true}
		}
		return nil
	default:
	}
	if !entry.claimOpening() {
		return nil
	}
	if entry.openingUpdate != nil {
		entry.playOpenRacers++
	}
	var resolution *core.Resolution
	if entry.opening != nil && (s.exact || entry.openingPinned || !m.preparedSourceCoolingDownLocked(ctx, s.ident.key, s.prefer, entry.opening, m.now())) {
		snapshot := *entry.opening
		if snapshot.ProfileIdentity == "" {
			snapshot.ProfileIdentity = entry.profileKey
		}
		resolution = &snapshot
	}
	return &warmPlayRace{id: id, entry: entry, resolution: resolution, viewer: entry.resolveViewer}
}

func (e *warmEntry) notifyCandidateChangedLocked() {
	if e.openingUpdate != nil {
		close(e.openingUpdate)
		e.openingUpdate = make(chan struct{})
	}
}

// claimWarmProbe arbitrates the probe after a speculative open. A Play
// taking over the open owns the probe until it admits a source or gives up.
func (m *Manager) claimWarmProbe(ctx context.Context, id identity, entry *warmEntry) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for m.warm[id] == entry && ctx.Err() == nil {
		if entry.playOpenRacers == 0 {
			entry.probing = true
			entry.notifyCandidateChangedLocked()
			return true
		}
		changed := entry.openingUpdate
		m.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
		m.mu.Lock()
	}
	return false
}

func (m *Manager) finishWarmRace(id identity, entry *warmEntry, playWon bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry.openingUpdate != nil {
		entry.playOpenRacers--
		entry.notifyCandidateChangedLocked()
	}
	entry.releaseOpeningClaim()
	if !playWon || m.warm[id] != entry {
		return
	}
	entry.cancelMu.Lock()
	inUse := entry.openingClaims > 0 || entry.openingTaken
	cancel := entry.cancel
	entry.cancelMu.Unlock()
	if inUse {
		return
	}
	select {
	case <-entry.done:
		// Preserve published facts for metadata and a later Play. End the
		// losing warm's optional work and let its worker release the source.
		entry.revokeExtras()
		if cancel != nil {
			cancel()
		}
	default:
		m.removeWarmLocked(id)
		entry.cancelOpening()
	}
}
