package debrid

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// refreshScopedQueue checks an earlier TorBox admission before rejecting a
// new one. An inconclusive read keeps the reservation. This does not change
// the provider's downloads or turn a status lookup into an add.
func (s *Service) refreshScopedQueue(ctx context.Context, rel core.Release, entries []*entry) {
	s.queuedMu.Lock()
	var key string
	var current queuedDownload
	for k, q := range s.queued {
		if strings.HasPrefix(k, scopedQueuePrefix) && q.provider != "" &&
			q.hash != strings.ToLower(strings.TrimSpace(rel.InfoHash)) && s.now().Sub(q.at) < queuedTTL {
			key, current = k, q
			break
		}
	}
	s.queuedMu.Unlock()
	if key == "" {
		return
	}
	for _, e := range entries {
		p, ok := e.p.(*torBox)
		if e.config().ID != current.provider || !ok || e.blocked(s.now()) != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if e.acquire(ctx) != nil {
			return
		}
		defer e.release()
		id := current.torrent
		if id == "" && current.queuedID != "" {
			state, err := p.followQueuedTorrent(ctx, current.hash, current.queuedHash, current.queuedID)
			if err != nil || state.StillQueued {
				return
			}
			id = state.TorrentID
			if id == "" {
				s.forgetQueuedKey(key, current)
				return
			}
		}
		if id != "" {
			item, err := p.torrent(ctx, id)
			if errors.Is(err, ErrGone) || err == nil && (item.DownloadPresent || item.DownloadFinished) {
				s.forgetQueuedKey(key, current)
			}
		}
		return
	}
}
