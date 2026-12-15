package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// backgroundWriteHold is how long one catalogue background transaction
// aims to hold SQLite's single writer. Playback progress, sessions, play
// queues and receipts queue behind it, and clients drop a server whose
// timeline reports stall for seconds. A batch sized in rows does not
// bound that: the same 32 detail titles took about 30 ms on an NVMe Mac
// and 1-5 s on a small Docker host (#804), so background batches are
// sized by the hold they measured.
const backgroundWriteHold = 150 * time.Millisecond

// holdSpec bounds a holdSizer: the first batch's rows and the range.
type holdSpec struct{ start, lo, hi int }

var (
	// Detail writes, counted in detail titles (each with its credits and
	// facets). Their recommendations are written after, as summaries.
	detailHold = holdSpec{start: 2, lo: 1, hi: detailBatchMax}
	// Season and episode rows, with their guest-star credits.
	seasonRowHold = holdSpec{start: 2, lo: 1, hi: detailBatchMax}
	// Summary rows (lists, recommendations, filmographies, the fill).
	summaryHold = holdSpec{start: 20, lo: 1, hi: syncWriteBatch}
	// Pending tally deltas one fold moves.
	tallyHold = holdSpec{start: 2000, lo: 200, hi: 20000}
	// Queued facet values one naming batch names.
	facetNameHold = holdSpec{start: 100, lo: 10, hi: facetIDBatch}
)

// holdSizer sizes a background write batch so that one transaction holds
// the writer about backgroundWriteHold. It shrinks at once when a batch
// ran long and grows by half at most when batches finish early, within
// the spec's range. The zero value starts at the spec's start.
type holdSizer struct {
	mu sync.Mutex
	n  int
}

// writeHolds are the catalogue's background batch sizers.
type writeHolds struct {
	detail, seasonRows, summary, tally, facetNames holdSizer
}

// size is the next batch's row count.
func (s *holdSizer) size(spec holdSpec) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n == 0 {
		s.n = min(max(spec.start, spec.lo), spec.hi)
	}
	return s.n
}

// observe records that a transaction of rows rows held the writer for took.
func (s *holdSizer) observe(spec holdSpec, rows int, took time.Duration) {
	if rows <= 0 || took <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n == 0 {
		s.n = min(max(spec.start, spec.lo), spec.hi)
	}
	want := spec.hi
	if per := took / time.Duration(rows); per > 0 {
		want = int(backgroundWriteHold / per)
	}
	if want < s.n {
		s.n = max(want, spec.lo)
		return
	}
	// A short batch (fewer rows were pending than the size) says little
	// about a full one: grow by half of what was measured at most.
	s.n = min(want, max(s.n, rows+rows/2+1), spec.hi)
}

// catalogWriteChunkBudget is the execution limit for interruptible SQL in a
// multi-title SQLite transaction. A single title still gets to finish, so a
// heavy title can make progress. An OS stall during commit can exceed it.
const catalogWriteChunkBudget = 200 * time.Millisecond

var errCatalogWriteChunkBudget = fmt.Errorf("catalog write chunk: %w", context.DeadlineExceeded)

// runWriteChunk starts the execution budget after writer admission. On error
// it releases the writer before a caller can retry with a smaller batch.
func (c *Catalog) runWriteChunk(ctx context.Context, budget time.Duration, write func(context.Context, *sql.Tx) error) (held time.Duration, err error) {
	return c.runWriteChunkWithOptions(ctx, budget, nil, write)
}

func (c *Catalog) runWriteChunkWithOptions(ctx context.Context, budget time.Duration, opts *sql.TxOptions, write func(context.Context, *sql.Tx) error) (held time.Duration, err error) {
	work := ctx
	var cancel context.CancelCauseFunc
	if budget > 0 {
		work, cancel = context.WithCancelCause(ctx)
		defer cancel(nil)
	}
	// Queue at the writer gate only a few at a time, so a foreground write
	// is never behind the whole background queue.
	releaseBG, err := store.BackgroundWrite(ctx, c.db)
	if err != nil {
		return 0, err
	}
	defer releaseBG()
	tx, err := c.db.BeginTx(work, opts)
	if err != nil {
		return 0, err
	}
	started := time.Now()
	defer func() {
		_ = tx.Rollback()
		held = time.Since(started)
	}()
	if cancel != nil {
		timer := time.AfterFunc(budget, func() { cancel(errCatalogWriteChunkBudget) })
		defer timer.Stop()
	}
	if err = write(work, tx); err == nil {
		err = work.Err()
		if err == nil {
			err = tx.Commit()
		}
	}
	if err != nil && ctx.Err() == nil && errors.Is(context.Cause(work), errCatalogWriteChunkBudget) {
		err = errCatalogWriteChunkBudget
	}
	return 0, err
}

// A queued writer gets its turn at the gate between transactions, including
// between a rollback and its retry. A deadline from the caller ends the batch.
func (c *Catalog) writeSummaryChunks(ctx context.Context, count int, write func(start, end int) (time.Duration, error)) error {
	for start := 0; start < count; {
		size := min(c.holds.summary.size(summaryHold), count-start)
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			if count > 1 {
				if err := store.WaitWALBudget(ctx, c.db); err != nil {
					return err
				}
			}
			held, err := write(start, start+size)
			c.holds.summary.observe(summaryHold, size, held)
			if errors.Is(err, errCatalogWriteChunkBudget) && size > 1 {
				size /= 2
				continue
			}
			if err != nil {
				return err
			}
			start += size
			break
		}
	}
	return nil
}
