package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/yenc"
)

var errByteBudget = errors.New("experiment byte budget exhausted")

// The budget counts complete decoded article payloads returned by the fetcher.
// Wire overhead, failed decodes, retries and provider-side hedges are separate
// from these bytes. Every in-flight fetch holds a reservation up to its decode limit.
type byteBudget struct {
	mu       sync.Mutex
	limit    int64
	used     int64
	reserved int64
	changed  chan struct{}
}

func (b *byteBudget) reserve(ctx context.Context, ceiling, listed, minimum int64) (int64, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		b.mu.Lock()
		left := min(ceiling, b.limit) - b.used
		if left <= 0 || left < minimum {
			b.mu.Unlock()
			return 0, errByteBudget
		}
		want := min(left, int64(yenc.DefaultMaxSize))
		// The listed size estimates an encoded article. Use it to size
		// the reservation without assuming that many decoded bytes.
		if listed > 0 {
			want = min(want, max(listed, minimum*2, 64<<10))
		}
		if available := left - b.reserved; available >= want {
			b.reserved += want
			b.mu.Unlock()
			return want, nil
		}
		if b.changed == nil {
			b.changed = make(chan struct{})
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-changed:
		}
	}
}

func (b *byteBudget) settle(reserved, used int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used += used
	b.reserved -= reserved
	if b.changed != nil {
		close(b.changed)
		b.changed = nil
	}
}

func (b *byteBudget) remaining() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.limit - b.used
}

type faultFetcher struct {
	core.ArticleFetcher
	deny    map[string]bool
	sizes   map[string]int64
	ledger  *byteBudget
	ceiling int64

	bytes     atomic.Int64
	calls     atomic.Int64
	exhausted atomic.Bool
}

func newBudgetFetcher(fetch core.ArticleFetcher, ledger *byteBudget, ceiling int64, doc *nzb.NZB) *faultFetcher {
	sizes := make(map[string]int64)
	for _, f := range doc.Files {
		for _, seg := range f.Segments {
			sizes[seg.MessageID] = max(sizes[seg.MessageID], seg.Bytes)
			for _, id := range seg.Alternates {
				sizes[id] = max(sizes[id], seg.Bytes)
			}
		}
	}
	return &faultFetcher{ArticleFetcher: fetch, ledger: ledger, ceiling: ceiling, sizes: sizes}
}

func (f *faultFetcher) BodyPart(ctx context.Context, id string, g []string, p core.Priority) ([]byte, core.ArticlePart, error) {
	return f.BodyPartBurst(ctx, id, g, p, time.Time{})
}

func (f *faultFetcher) BodyPartBurst(ctx context.Context, id string, g []string, p core.Priority, until time.Time) ([]byte, core.ArticlePart, error) {
	if err := ctx.Err(); err != nil {
		return nil, core.ArticlePart{}, err
	}
	if f.deny[id] {
		return nil, core.ArticlePart{}, core.ErrArticleMissing
	}
	var minimum int64
	for {
		reserved, err := f.ledger.reserve(ctx, f.ceiling, f.sizes[id], minimum)
		if err != nil {
			if errors.Is(err, errByteBudget) {
				f.exhausted.Store(true)
			}
			return nil, core.ArticlePart{}, err
		}

		bounded := usenet.WithArticleDecodeLimit(ctx, reserved)
		f.calls.Add(1)
		var data []byte
		var part core.ArticlePart
		if burst, ok := f.ArticleFetcher.(core.BurstArticleFetcher); ok && !until.IsZero() {
			data, part, err = burst.BodyPartBurst(bounded, id, g, p, until)
		} else {
			data, part, err = f.ArticleFetcher.BodyPart(bounded, id, g, p)
		}
		if int64(len(data)) > reserved || errors.Is(err, usenet.ErrArticleDecodeLimit) {
			f.ledger.settle(reserved, 0)
			// A listing can understate its size. Retry only with a larger
			// reservation, up to the budget and the normal decoder limit.
			if reserved < yenc.DefaultMaxSize {
				minimum = reserved + 1
				continue
			}
			f.exhausted.Store(true)
			return nil, core.ArticlePart{}, errByteBudget
		}
		if err != nil {
			data = nil
		}
		used := int64(len(data))
		f.ledger.settle(reserved, used)
		f.bytes.Add(used)
		return data, part, err
	}
}

func (f *faultFetcher) Body(ctx context.Context, id string, g []string, p core.Priority) ([]byte, error) {
	b, _, err := f.BodyPart(ctx, id, g, p)
	return b, err
}

func experimentFailure(ctx context.Context, err error, exhausted bool) string {
	switch {
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case exhausted, errors.Is(err, errByteBudget):
		return "budget-exhausted"
	default:
		return ""
	}
}
