package debrid

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

type playTrialsKey struct{}

type PlayTrials struct {
	playback bool
	protect  func(Payload) bool
	mu       sync.Mutex
	adds     []*playTrial
	writes   map[string]map[string]func(context.Context)
	closed   bool
	closing  bool
	active   int
	idle     chan struct{}
}

// Preserve the internal tracker name used by acquisition code.
type playTrials = PlayTrials

type playTrial struct {
	owner            *PlayTrials
	svc              *Service
	entry            *entry
	p                Payload
	reused, removing bool // guarded by svc.playTrialsMu
}

func NewPlaybackTrials(protect func(Payload) bool) *PlayTrials {
	return &PlayTrials{playback: true, protect: protect}
}

func forPlaybackTrial(ctx context.Context) bool {
	t, _ := ctx.Value(playTrialsKey{}).(*PlayTrials)
	return t != nil && t.playback
}

// TrackPlayTrials records account items created during preparation of one
// Play. After rejecting or closing candidates, call finish with the winner.
func TrackPlayTrials(ctx context.Context) (context.Context, func([]byte, core.MediaSource)) {
	trials := new(PlayTrials)
	return trials.Context(ctx), func(keep []byte, source core.MediaSource) {
		trials.Finish(keep, source)
	}
}

func (t *PlayTrials) Context(ctx context.Context) context.Context {
	if existing, _ := ctx.Value(playTrialsKey{}).(*PlayTrials); existing == t {
		return ctx
	}
	return context.WithValue(ctx, playTrialsKey{}, t)
}

func beginPlayTrialAcquire(ctx context.Context) (func(), bool) {
	t, _ := ctx.Value(playTrialsKey{}).(*PlayTrials)
	if t == nil {
		return func() {}, true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		return nil, false
	}
	if t.active == 0 {
		t.idle = make(chan struct{})
	}
	t.active++
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.active--
		if t.active == 0 {
			close(t.idle)
		}
	}, true
}

// StagePlayVault holds descriptor writes until Play knows which candidate won.
// The same hash may have both a file listing and a resolver choice to persist.
func StagePlayVault(ctx context.Context, hash, kind string, write func(context.Context)) bool {
	t, _ := ctx.Value(playTrialsKey{}).(*PlayTrials)
	if t == nil || hash == "" || (core.KeepWork(ctx) && !core.ExplicitPlay(ctx)) {
		return false
	}
	hash = strings.ToLower(hash)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return true
	}
	if t.writes == nil {
		t.writes = make(map[string]map[string]func(context.Context))
	}
	if t.writes[hash] == nil {
		t.writes[hash] = make(map[string]func(context.Context))
	}
	t.writes[hash][kind] = write
	return true
}

func (t *PlayTrials) Finish(keep []byte, source core.MediaSource) {
	t.mu.Lock()
	t.closing = true
	idle := t.idle
	t.mu.Unlock()
	if idle != nil {
		<-idle
	}
	t.settle(keep, source, true)
}

func (t *PlayTrials) RejectAlternates(keep []byte, source core.MediaSource) {
	t.settle(keep, source, false)
}

// Reject retires a source after its replacement has been published and all
// readers have released the old generation.
func (t *PlayTrials) Reject(oldData, nextData []byte, source core.MediaSource) {
	old, _ := DecodePayload(oldData)
	next, _ := DecodePayload(nextData)
	if route, ok := source.(interface{ playTrialPayload() Payload }); ok {
		old = route.playTrialPayload()
	}
	if old.InfoHash == "" || old.InfoHash == next.InfoHash {
		return
	}
	t.mu.Lock()
	var trial *playTrial
	for i, item := range t.adds {
		if sameTrial(item.p, old) {
			trial = item
			t.adds = append(t.adds[:i], t.adds[i+1:]...)
			break
		}
	}
	jobs := t.writes[old.InfoHash]
	delete(t.writes, old.InfoHash)
	t.mu.Unlock()
	if trial == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if trial.finish(ctx, Payload{}) {
		writeTrialVault(ctx, jobs)
	}
}

func writeTrialVault(ctx context.Context, jobs map[string]func(context.Context)) {
	for _, kind := range []string{"choice", "files", "title", "health"} {
		if write := jobs[kind]; write != nil {
			write(ctx)
		}
	}
}

func (t *PlayTrials) settle(keep []byte, source core.MediaSource, final bool) {
	winner, _ := DecodePayload(keep)
	if route, ok := source.(interface{ playTrialPayload() Payload }); ok {
		winner = route.playTrialPayload()
	}
	t.mu.Lock()
	adds, writes := t.adds, t.writes
	t.adds, t.writes = nil, nil
	if final {
		t.closed = true
	} else {
		for _, trial := range adds {
			if sameTrial(trial.p, winner) {
				t.adds = append(t.adds, trial)
			}
		}
		if winner.InfoHash != "" && writes[winner.InfoHash] != nil {
			t.writes = map[string]map[string]func(context.Context){winner.InfoHash: writes[winner.InfoHash]}
			delete(writes, winner.InfoHash)
		}
	}
	t.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	retain := map[string]bool{winner.InfoHash: true}
	for _, trial := range adds {
		if !final && sameTrial(trial.p, winner) {
			continue
		}
		if trial.finish(ctx, winner) {
			retain[trial.p.InfoHash] = true
		}
	}
	for hash, jobs := range writes {
		if retain[hash] {
			writeTrialVault(ctx, jobs)
		}
	}
}

func sameTrial(p, other Payload) bool {
	return p.Provider == other.Provider && p.TorrentID == other.TorrentID
}

// ReusePlaySource protects a shared open that bypasses Engine.Open.
func ReusePlaySource(ctx context.Context, source core.MediaSource) bool {
	if route, ok := source.(interface{ playTrialService() (*Service, Payload) }); ok {
		svc, p := route.playTrialService()
		return svc.reusePlayTrial(ctx, p, false)
	}
	return true
}

func (s *httpSource) playTrialService() (*Service, Payload) {
	return s.f.e.svc, s.playTrialPayload()
}

func (s *httpSource) playTrialPayload() Payload {
	p, _ := s.f.payload()
	return p
}

func (s *Service) trackPlayTrial(ctx context.Context, e *entry, p Payload) bool {
	owner, _ := ctx.Value(playTrialsKey{}).(*PlayTrials)
	if owner == nil || p.TorrentID == "" {
		return false
	}
	trial := &playTrial{owner: owner, svc: s, entry: e, p: p}
	key := leaseKey{p.Provider, p.TorrentID}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	s.playTrialsMu.Lock()
	defer s.playTrialsMu.Unlock()
	if owner.closed || s.playTrials[key] != nil {
		return false
	}
	if s.playTrials == nil {
		s.playTrials = make(map[leaseKey]*playTrial)
	}
	s.playTrials[key] = trial
	owner.adds = append(owner.adds, trial)
	return true
}

func (s *Service) reusePlayTrial(ctx context.Context, p Payload, added bool) bool {
	owner, _ := ctx.Value(playTrialsKey{}).(*PlayTrials)
	key := leaseKey{p.Provider, p.TorrentID}
	account := s.accountOf(p.Provider)
	s.playTrialsMu.Lock()
	defer s.playTrialsMu.Unlock()
	s.takeUpLocked(removalKey{account, p.TorrentID})
	if trial := s.playTrials[key]; trial != nil {
		if trial.removing {
			return false
		}
		if trial.owner != owner {
			trial.reused = true
		}
	}
	if s.removedTrials != nil {
		if added {
			s.removedTrials.Remove(key)
		} else if _, removed := s.removedTrials.Get(key); removed {
			return false
		}
	}
	return true
}

func (t *playTrial) finish(ctx context.Context, winner Payload) bool {
	p, s, e := t.p, t.svc, t.entry
	key := leaseKey{p.Provider, p.TorrentID}
	removed := false
	defer func() {
		s.playTrialsMu.Lock()
		defer s.playTrialsMu.Unlock()
		if removed {
			if s.removedTrials == nil {
				s.removedTrials = lru.New(lru.Options[leaseKey, struct{}]{MaxEntries: 1024})
			}
			s.removedTrials.Add(key, struct{}{})
		}
		delete(s.playTrials, key)
	}()
	if sameTrial(p, winner) || (t.owner != nil && t.owner.protect != nil && t.owner.protect(p)) {
		return true
	}
	if s.entryByID(p.Provider) != e || e.blocked(s.now()) != nil || e.acquire(ctx) != nil {
		return false
	}
	defer e.release()
	s.playTrialsMu.Lock()
	if t.reused {
		s.playTrialsMu.Unlock()
		return true
	}
	t.removing = true
	s.playTrialsMu.Unlock()
	s.mediaPausedMu.RLock()
	engine := s.mediaEngine
	s.mediaPausedMu.RUnlock()
	if engine != nil && engine.openTorrents()[key] {
		return true
	}
	snap, err := removeProviderItem(ctx, nil, reasonReadyLoser, p.TorrentID, true, s.mayRemove(p.Provider), e.p.Remove)
	if snap.key.Veto == vetoRule {
		// The rule keeps it: as after a failed delete, nothing else changes.
		s.claimRemoval(e, p.TorrentID, snap, false)
		return false
	}
	if snap.key.Veto != "" {
		s.claimRemoval(e, p.TorrentID, snap, false)
		return true
	}
	s.observe(e, err)
	if err != nil && !errors.Is(err, ErrGone) {
		s.log.Debug("debrid: rejected Play trial retained", "provider", p.Provider)
		s.claimRemoval(e, p.TorrentID, snap, false)
		return false
	}
	removed = true
	s.claimRemoval(e, p.TorrentID, snap, true)
	if e.api != nil {
		key := answerKey{hash: p.InfoHash}
		if a := e.api.answer(ctx, key, e.api.now()); a.torrentID == p.TorrentID {
			e.api.writeAnswer(ctx, key, learnedAnswer{}, e.api.now())
		}
	}
	if s.db != nil {
		_, _ = s.db.ExecContext(ctx, `UPDATE debrid_torrents SET torrent_id = '' WHERE provider_id = ? AND info_hash = ? AND torrent_id = ?`,
			p.Provider, p.InfoHash, p.TorrentID)
		s.verdictWriter.enqueuePayload(s, p.Key, payloadWrite{provider: p.Provider, torrentID: p.TorrentID})
	}
	return false
}
