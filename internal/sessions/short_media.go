package sessions

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type shortMediaDelivery struct {
	row      core.PlaySession
	reads    map[*shortMediaRead]struct{}
	lifetime context.Context
}
type shortMediaRead struct{ cancel context.CancelFunc }

func (d shortMediaDelivery) active(now time.Time) bool {
	return d.lifetime.Err() == nil && (len(d.reads) != 0 || now.Sub(d.row.LastActive) <= core.PlayingEvidenceWindowShort)
}

// TrackExtraMedia meters direct and proxied extras through the same delivery
// observation as preview grants. Ranges for the same device and clip share a row.
func (b *Broker) TrackExtraMedia(w http.ResponseWriter, r *http.Request, row core.PlaySession) (http.ResponseWriter, *http.Request, func()) {
	key := fmt.Sprintf("%q/%d/%q/%d", row.Client.Protocol, row.UserID, row.ClientID, row.Key)
	row.ID = fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	return b.trackShortMedia(w, r, row, context.Background())
}

func (b *Broker) trackShortMedia(w http.ResponseWriter, r *http.Request, row core.PlaySession, lifetime context.Context) (http.ResponseWriter, *http.Request, func()) {
	if r.Method != http.MethodGet {
		return w, r, func() {}
	}
	ctx, cancel := context.WithCancel(r.Context())
	read := &shortMediaRead{cancel: cancel}
	delivered := false
	w = frontend.MeterMediaResponse(w, func(int) {
		if delivered {
			return
		}
		delivered = true
		b.shortMediaMu.Lock()
		defer b.shortMediaMu.Unlock()
		if ctx.Err() != nil || lifetime.Err() != nil {
			return
		}
		now := b.deps.Now()
		d, exists := b.shortMedia[row.ID]
		if !exists || !d.active(now) {
			b.pruneShortMediaLocked(now)
			if b.shortMedia == nil {
				b.shortMedia = make(map[string]shortMediaDelivery)
			}
			row.StartedAt = now
			row.Decision = core.DecisionDirectPlay
			row.Liveness = core.SessionLivenessPlaying
			row.IndependentRead = true
			d = shortMediaDelivery{row: row, lifetime: lifetime, reads: make(map[*shortMediaRead]struct{})}
		}
		d.row.LastActive = now
		d.reads[read] = struct{}{}
		b.shortMedia[row.ID] = d
	})
	return w, r.WithContext(ctx), func() {
		cancel()
		if !delivered {
			return
		}
		b.shortMediaMu.Lock()
		defer b.shortMediaMu.Unlock()
		if d, ok := b.shortMedia[row.ID]; ok {
			if _, exists := d.reads[read]; exists {
				delete(d.reads, read)
				d.row.LastActive = b.deps.Now()
				b.shortMedia[row.ID] = d
			}
		}
	}
}

func (b *Broker) pruneShortMediaLocked(now time.Time) {
	for id, d := range b.shortMedia {
		if !d.active(now) {
			delete(b.shortMedia, id)
		}
	}
}

// ShortMediaSessions snapshots streams while they deliver and briefly between
// ranges. Its mutex is separate because playback callbacks can hold b.mu.
func (b *Broker) ShortMediaSessions() []*core.PlaySession {
	b.shortMediaMu.Lock()
	defer b.shortMediaMu.Unlock()
	b.pruneShortMediaLocked(b.deps.Now())
	out := make([]*core.PlaySession, 0, len(b.shortMedia))
	for _, d := range b.shortMedia {
		row := d.row
		out = append(out, &row)
	}
	return out
}

func (b *Broker) stopShortMedia(id string) bool {
	b.shortMediaMu.Lock()
	defer b.shortMediaMu.Unlock()
	d, ok := b.shortMedia[id]
	for read := range d.reads {
		read.cancel()
	}
	delete(b.shortMedia, id)
	return ok
}
