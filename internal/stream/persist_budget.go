package stream

import (
	"context"

	"github.com/braedonsaunders/ether/internal/hoststat"
)

// Charge decoded media before making it available to readers. Once an
// article is published, a reader can request more even if the disk write has
// stalled. Waiting here keeps that work bounded by the requesting reads.
func (e *Engine) reserveSegmentWrite(ctx context.Context, size int64) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		e.mu.Lock()
		budget := min(128<<20, hoststat.OptionalMemoryLimit()/32)
		// An unusually large article can still be written on its own.
		if e.persistBytes == 0 || size <= budget-e.persistBytes {
			e.persistBytes += size
			e.mu.Unlock()
			return func() {
				e.mu.Lock()
				e.persistBytes -= size
				close(e.persistRoom)
				e.persistRoom = make(chan struct{})
				e.mu.Unlock()
			}, nil
		}
		room := e.persistRoom
		e.mu.Unlock()
		select {
		case <-room:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
