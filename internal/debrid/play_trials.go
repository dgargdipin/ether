package debrid

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

type playTrialsKey struct{}

type playTrials struct {
	mu   sync.Mutex
	adds []*playTrial
}

type playTrial struct {
	owner            *playTrials
	svc              *Service
	entry            *entry
	p                Payload
	reused, removing bool // guarded by svc.playTrialsMu
}

// TrackPlayTrials records account items created during preparation of one
// Play. After rejecting or closing candidates, call finish with the winner.
func TrackPlayTrials(ctx context.Context) (context.Context, func([]byte, core.MediaSource)) {
	trials := new(playTrials)
	return context.WithValue(ctx, playTrialsKey{}, trials), func(keep []byte, source core.MediaSource) {
		winner, _ := DecodePayload(keep)
		if route, ok := source.(interface{ playTrialPayload() Payload }); ok {
			winner = route.playTrialPayload()
		}
		trials.mu.Lock()
		adds := trials.adds
		trials.adds = nil
		trials.mu.Unlock()
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, trial := range adds {
			trial.finish(cleanup, winner)
		}
	}
}

func (s *httpSource) playTrialPayload() Payload {
	p, _ := s.f.payload()
	return p
}

func (s *Service) trackPlayTrial(ctx context.Context, e *entry, p Payload) bool {
	owner, _ := ctx.Value(playTrialsKey{}).(*playTrials)
	if owner == nil || p.TorrentID == "" {
		return false
	}
	trial := &playTrial{owner: owner, svc: s, entry: e, p: p}
	key := leaseKey{p.Provider, p.TorrentID}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	s.playTrialsMu.Lock()
	defer s.playTrialsMu.Unlock()
	if s.playTrials[key] != nil {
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
	owner, _ := ctx.Value(playTrialsKey{}).(*playTrials)
	key := leaseKey{p.Provider, p.TorrentID}
	s.playTrialsMu.Lock()
	defer s.playTrialsMu.Unlock()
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

func (t *playTrial) finish(ctx context.Context, winner Payload) {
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
	if p.Provider == winner.Provider && p.TorrentID == winner.TorrentID {
		return
	}
	if s.entryByID(p.Provider) != e || e.blocked(s.now()) != nil || e.acquire(ctx) != nil {
		return
	}
	defer e.release()
	if mayRemove := s.mayRemove(p.Provider); mayRemove != nil && !mayRemove(ctx, p.TorrentID) {
		return
	}
	s.playTrialsMu.Lock()
	if t.reused {
		s.playTrialsMu.Unlock()
		return
	}
	t.removing = true
	s.playTrialsMu.Unlock()
	err := e.p.Remove(ctx, p.TorrentID)
	s.observe(e, err)
	if err != nil && !errors.Is(err, ErrGone) {
		s.log.Debug("debrid: rejected Play trial retained", "provider", p.Provider)
		return
	}
	removed = true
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
}
