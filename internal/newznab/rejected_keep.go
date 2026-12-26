package newznab

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Unplayable NZBs are kept in the vault from a small background queue, so
// keeping them never delays the caller. A full queue drops the document: it
// is then simply not kept, as before.
const (
	rejectedQueueLimit = 16
	rejectedQueueBytes = 32 << 20
	// rejectedCancelWait bounds the wait for a cancelled write at shutdown.
	rejectedCancelWait = 2 * time.Second
)

type rejectedKeeper struct {
	mu      sync.Mutex
	queue   []rejectedJob
	bytes   int           // queued documents and the one being written
	idle    chan struct{} // open while the writer runs
	dropped int
}

// rejectedKeepers is what the keepers of one cache writer's clients share:
// the writers' context, cancelled when closing runs out of time, and the
// count of running writers. A client a reload removed keeps using it, so
// payloads already accepted for it are still kept and its writer is still
// joined when the cache writer closes.
type rejectedKeepers struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	closed  bool
	running sync.WaitGroup
	// grace starts the wait after the cancel; tests replace it.
	grace func() <-chan time.Time
}

type rejectedJob struct {
	ctx context.Context
	req vault.PutRequest
}

// unplayable reports a store refusal the vault can keep as a rejected record.
func unplayable(err error) bool {
	return errors.Is(err, core.ErrNotMediaFile) || errors.Is(err, nzb.ErrTooManyMissingPieces)
}

func (c *Client) keepRejected(ctx context.Context, req vault.PutRequest) {
	g, k := c.keepers, &c.rejected
	g.mu.Lock()
	defer g.mu.Unlock()
	k.mu.Lock()
	defer k.mu.Unlock()
	if g.closed || len(k.queue) >= rejectedQueueLimit || k.bytes+len(req.NZB) > rejectedQueueBytes {
		k.dropped++
		return
	}
	req.NZB, req.KeepRejected = bytes.Clone(req.NZB), true
	// The keep is not the caller's work: it carries none of the caller's
	// context (deadline, accounting or statement counters), only the record
	// of the download it settles.
	if g.ctx == nil {
		g.ctx, g.cancel = context.WithCancel(context.Background())
	}
	k.queue = append(k.queue, rejectedJob{ctx: withFetchRecord(g.ctx, fetchRecordFrom(ctx)), req: req})
	k.bytes += len(req.NZB)
	if k.idle == nil {
		k.idle = make(chan struct{})
		g.running.Add(1)
		go c.writeRejected(k.idle)
	}
}

func (c *Client) writeRejected(idle chan struct{}) {
	k := &c.rejected
	defer c.keepers.running.Done()
	for {
		k.mu.Lock()
		if len(k.queue) == 0 {
			k.idle = nil
			close(idle)
			k.mu.Unlock()
			return
		}
		job := k.queue[0]
		k.queue[0] = rejectedJob{}
		k.queue = k.queue[1:]
		k.mu.Unlock()
		var err error
		if job.ctx.Err() == nil { // shutdown drops what is left
			ctx, cancel := context.WithTimeout(job.ctx, 30*time.Second)
			var key vault.Key
			key, err = c.vault.Put(ctx, job.req)
			cancel()
			c.settleFetchRecord(job.ctx, key, err)
		}
		k.mu.Lock()
		k.bytes -= len(job.req.NZB)
		k.mu.Unlock()
		if rejected := (*vault.RejectedError)(nil); errors.As(err, &rejected) {
			c.log.Info("kept unplayable indexer release in vault", "reason", rejected.Reason)
		}
	}
}

// close stops taking documents and waits for every running writer until
// the deadline; then it cancels what is left and waits at most
// rejectedCancelWait more, once for all of them. A write that ignores the
// cancel is left behind.
func (g *rejectedKeepers) closeWithin(d time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	g.close(ctx.Done())
}

func (g *rejectedKeepers) close(deadline <-chan struct{}) {
	g.mu.Lock()
	g.closed = true
	cancel := g.cancel
	g.mu.Unlock()
	done := make(chan struct{})
	go func() {
		g.running.Wait()
		close(done)
	}()
	select {
	case <-done:
		if cancel != nil {
			cancel()
		}
	case <-deadline:
		if cancel != nil {
			cancel()
		}
		grace := g.grace
		if grace == nil {
			grace = func() <-chan time.Time { return time.After(rejectedCancelWait) }
		}
		select {
		case <-done:
		case <-grace():
		}
	}
}
