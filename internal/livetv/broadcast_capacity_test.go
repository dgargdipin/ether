package livetv

import (
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestBroadcastAdmissionReclaimsAbandonedViewer(t *testing.T) {
	for _, state := range []string{"abandoned", "active", "paused"} {
		t.Run(state, func(t *testing.T) {
			now := time.Now()
			s := &Service{
				o:        Options{Now: func() time.Time { return now }, Logger: slog.New(slog.DiscardHandler)},
				sessions: make(map[string]*session),
			}
			s.broadcasts.reclaimViewers = s.reclaimAbandonedBroadcastViewers
			t.Cleanup(s.broadcasts.close)
			used := make(chan struct{}, 1)
			format := smallBroadcastFormat()
			runner := &slotAwareFakeRunner{
				format: format,
				startEnc: func(transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
					select {
					case used <- struct{}{}:
					default:
						return nil, transcode.ErrTooManyTranscodes
					}
					return &closableEncoder{
						tracked: &broadcastFakeEncoder{},
						onClose: sync.OnceFunc(func() { <-used }),
					}, nil
				},
			}
			acquire := func(channel string) (*broadcastLease, error) {
				return s.broadcasts.acquire(t.Context(), broadcastKey{channelID: channel}, channel, core.Decision{}, func() (*broadcast, error) {
					return newBroadcast(t.Context(), runner, broadcastFakePlanner{}, format)
				})
			}
			old, err := acquire("old")
			if err != nil {
				t.Fatal(err)
			}
			ss := &session{
				info:      SessionInfo{ID: "old-viewer", StartedAt: now, UserID: 1, Channel: Channel{ID: "old"}},
				broadcast: old,
				ctx:       t.Context(),
				ready:     true,
				last:      now,
			}
			s.sessions[ss.info.ID] = ss
			now = now.Add(core.PlayingEvidenceWindowDirect)
			switch state {
			case "active":
				ss.activeReads.Add(1)
			case "paused":
				// A paused player keeps reporting its state; manifest polls alone do not.
				ss.lastControl = now
			}
			next, err := acquire("next")
			if state == "abandoned" {
				if err != nil {
					t.Fatal(err)
				}
				defer next.close()
				if !ss.isClosed() || s.sessions[ss.info.ID] != nil {
					t.Fatal("old viewer still attached")
				}
			} else if !errors.Is(err, transcode.ErrTooManyTranscodes) || ss.isClosed() {
				t.Fatalf("admission error = %v, previous viewer closed = %v", err, ss.isClosed())
			}
		})
	}
}
