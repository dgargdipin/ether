package sessions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// SourceHistoryWriter stores facts from accepted samples, ordered first by
// session epoch and then by the sample number assigned before persistence.
// Implementations must honor cancellation, including during transaction commit.
type SourceHistoryWriter interface {
	BeginSourceSession(context.Context) (int64, error)
	RecordLastSource(context.Context, int64, core.RatingKey, int64, int64, core.PlaybackSourceObservation) error
}

type sourceHistorySession struct {
	id        string
	epoch     int64       // owned by the history writer
	lostStart atomic.Bool // the queue evicted the session's initial admission
}

type sourceHistorySample struct {
	viewer, epoch, sequence int64
	item                    core.RatingKey
	source                  core.PlaybackSourceObservation
	session                 *sourceHistorySession
	opened                  bool
}

type sourceHistoryKey struct {
	viewer int64
	item   core.RatingKey
}

func (s sourceHistorySample) key() sourceHistoryKey {
	return sourceHistoryKey{s.viewer, s.item}
}

func (b *Broker) forgetPendingHistoryLocked(sample sourceHistorySample) {
	if current, ok := b.historyPending[sample.key()]; ok &&
		current.session == sample.session && current.epoch == sample.epoch && current.sequence == sample.sequence {
		delete(b.historyPending, sample.key())
	}
}

// PendingLastSource exposes accepted local observations while their durable
// writer catches up. Cluster reads continue to use the shared epoch order.
func (b *Broker) PendingLastSource(viewer int64, item core.RatingKey) (*core.PlaybackSourceHistory, bool) {
	b.mu.Lock()
	sample, ok := b.historyPending[sourceHistoryKey{viewer, item}]
	b.mu.Unlock()
	if !ok {
		return nil, false
	}
	source := sample.source
	if source.Revision == "" {
		return nil, true
	}
	out := &core.PlaybackSourceHistory{Revision: source.Revision, VideoCodec: source.VideoCodec, Height: source.Height}
	if source.ReleaseID != "" {
		sum := sha256.Sum256([]byte(source.ReleaseID))
		out.ReleaseDigest = hex.EncodeToString(sum[:])
	}
	if source.HDR != nil {
		hdr := *source.HDR
		out.HDR = &hdr
	}
	return out, true
}

// startSourceHistoryLocked orders the opened-file observation with the
// session's later samples. The caller already captured the facts in memory.
func (b *Broker) startSourceHistoryLocked(s *brokerSession, source core.PlaybackSourceObservation) {
	s.history = &sourceHistorySession{id: s.public.ID}
	if source.Revision != "" {
		s.historySequence++
	}
	b.enqueueSourceHistoryLocked(sourceHistorySample{
		viewer: s.public.ViewerID, item: s.public.Item, sequence: s.historySequence,
		session: s.history, opened: true, source: source,
	})
}

// recordSourceHistory runs under the session owner gate. Capturing the
// observation before enqueue preserves it even if the source is then retired.
func (b *Broker) recordSourceHistory(ctx context.Context, s *brokerSession) {
	snapshotter, ok := b.deps.Playback.(core.PlaybackSourceSnapshot)
	if !ok || b.historyQueue == nil {
		return
	}
	source, err := snapshotter.CurrentSource(ctx, s.playID)
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	current := b.sessions[s.public.ID]
	if b.closed || current == nil || current.playID != s.playID {
		return
	}
	if current.history == nil && current.historyEpoch <= 0 {
		return
	}
	current.historySequence++
	b.enqueueSourceHistoryLocked(sourceHistorySample{
		viewer: current.public.ViewerID, item: current.public.Item, epoch: current.historyEpoch,
		sequence: current.historySequence, session: current.history, source: source,
	})
}

// enqueueSourceHistoryLocked keeps the newest sample on overflow. If an
// initial admission is evicted, old reports must not mint an epoch after a
// newer session. The worker owns any sample it has already taken.
func (b *Broker) enqueueSourceHistoryLocked(sample sourceHistorySample) {
	if b.sessionBarriers != nil && sample.sequence != 0 {
		if b.historyPending == nil {
			b.historyPending = make(map[sourceHistoryKey]sourceHistorySample)
		}
		b.historyPending[sample.key()] = sample
	}
	select {
	case b.historyQueue <- sample:
		return
	default:
	}
	select {
	case oldest := <-b.historyQueue:
		b.forgetPendingHistoryLocked(oldest)
		if oldest.opened && oldest.session != nil {
			oldest.session.lostStart.Store(true)
		}
		if b.deps.OnEventError != nil {
			b.deps.OnEventError(errors.New("sessions: source history queue full; replaced an older sample"))
		}
	default:
	}
	b.historyQueue <- sample
}

func (b *Broker) runSourceHistory(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case sample, ok := <-b.historyQueue:
			if !ok || ctx.Err() != nil {
				return
			}
			err := store.RetryWrite(ctx, time.Second, func(attempt context.Context) error {
				return b.writeSourceHistory(attempt, sample)
			})
			b.mu.Lock()
			b.forgetPendingHistoryLocked(sample)
			b.mu.Unlock()
			if err != nil && b.deps.OnEventError != nil {
				b.deps.OnEventError(err)
			}
		}
	}
}

func (b *Broker) writeSourceHistory(ctx context.Context, sample sourceHistorySample) error {
	epoch := sample.epoch // restored distributed sessions carry a durable epoch
	if session := sample.session; session != nil {
		if session.epoch == 0 {
			if !sample.opened || session.lostStart.Load() {
				return nil
			}
			epoch, err := b.deps.SourceHistory.BeginSourceSession(ctx)
			if err != nil {
				return err
			}
			session.epoch = epoch
			b.mu.Lock()
			if current := b.sessions[session.id]; current != nil && current.history == session {
				current.historyEpoch = epoch
			}
			b.mu.Unlock()
		}
		epoch = session.epoch
	}
	if sample.opened && sample.source.Revision == "" {
		return nil
	}
	return b.deps.SourceHistory.RecordLastSource(ctx, sample.viewer, sample.item, epoch, sample.sequence, sample.source)
}

// drainSourceHistory gives queued commits time to finish before store shutdown.
// A cancelled attempt joins the production writer's connection rollback.
func (b *Broker) drainSourceHistory() {
	if b.historyDone == nil {
		return
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	defer b.historyCancel()
	select {
	case <-b.historyDone:
		return
	case <-deadline.C:
		b.historyCancel()
		if b.deps.OnEventError != nil {
			b.deps.OnEventError(errors.New("sessions: source history drain expired"))
		}
	}
	join := time.NewTimer(time.Second)
	defer join.Stop()
	select {
	case <-b.historyDone:
	case <-join.C:
		if b.deps.OnEventError != nil {
			b.deps.OnEventError(errors.New("sessions: source history writer did not stop after cancellation"))
		}
	}
}
