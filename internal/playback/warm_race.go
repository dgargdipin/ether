package playback

import (
	"context"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

type warmOpenOwnerKey struct{}
type warmOpenWinnerKey struct{}
type warmPlayRaceKey struct{}

const (
	warmRacePending uint32 = iota
	warmRaceWarm
	warmRacePlay
)

type warmPlayRace struct {
	entry      *warmEntry
	resolution *core.Resolution
	winner     atomic.Uint32
}

func warmRaceFrom(ctx context.Context) *warmPlayRace {
	race, _ := ctx.Value(warmPlayRaceKey{}).(*warmPlayRace)
	return race
}

func isWarmPlay(ctx context.Context) bool {
	return core.ExplicitPlay(ctx) || core.IsPlaybackDelivery(ctx)
}

// selectInitial gives Play its own selection immediately when a compatible
// warm-up is still working. Warm publication can interrupt that selection
// before admission. Both candidates go through the normal playback gates.
func (m *Manager) selectInitial(ctx context.Context, s *session, profile core.QualityProfile, admit func(*generation) error) (selected *generation, err error) {
	ctx, finishTrials := debrid.TrackPlayTrials(ctx)
	defer func() {
		if selected == nil {
			finishTrials(nil, nil)
			return
		}
		finishTrials(selected.res.NZB, selected.src)
	}()
	if !isWarmPlay(ctx) || core.CachedIndexerSearch(ctx) || core.IndexerPurpose(ctx) == core.IndexerPurposeDetail ||
		core.IsUnattendedSearch(ctx) || core.PrerollPreparation(ctx) ||
		s.caps.BroadcastReadyRelease != "" || s.offer.SameTier || !isAutoVersionSelector(s.prefer) {
		return m.selectInitialSource(ctx, s, profile, admit)
	}
	id, entry, resolution := m.claimPendingWarm(s, profile)
	if entry == nil {
		return m.selectInitialSource(ctx, s, profile, admit)
	}

	race := &warmPlayRace{entry: entry, resolution: resolution}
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

func (m *Manager) claimPendingWarm(s *session, profile core.QualityProfile) (identity, *warmEntry, *core.Resolution) {
	id := identity{userID: s.ident.userID, clientID: s.ident.clientID, key: s.ident.key, surface: s.ident.surface}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.warm[id]
	if entry == nil || !now.Before(entry.expires) {
		id, entry = m.compatibleWarmLocked(id, profile, s.caps, now, true)
	}
	if entry == nil || !warmSelectionMatches(entry, profile, s.caps) {
		return identity{}, nil, nil
	}
	select {
	case <-entry.done:
		return identity{}, nil, nil
	default:
	}
	if !entry.claimOpening() {
		return identity{}, nil, nil
	}
	var resolution *core.Resolution
	if entry.opening != nil {
		snapshot := *entry.opening
		if snapshot.ProfileIdentity == "" {
			snapshot.ProfileIdentity = entry.profileKey
		}
		resolution = &snapshot
	}
	return id, entry, resolution
}

func (m *Manager) finishWarmRace(id identity, entry *warmEntry, playWon bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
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
