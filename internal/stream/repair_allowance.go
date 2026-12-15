package stream

import (
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/braedonsaunders/ether/internal/yenc"
)

var errRepairAllowance = errors.New("repair download budget exhausted")

// repairAllowance counts decoded bytes returned to the flight that paid for
// them. Hot, disk and shared-flight hits never start a transfer of their own.
type repairAllowance struct {
	mu        sync.Mutex
	remaining int64
	reserved  int64
	changed   chan struct{}
}

func newRepairAllowance(limit int64) *repairAllowance {
	return &repairAllowance{remaining: limit, changed: make(chan struct{})}
}

func (a *repairAllowance) reserve(ctx context.Context, estimate int64) (int64, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		a.mu.Lock()
		if estimate > a.remaining {
			a.mu.Unlock()
			return 0, errRepairAllowance
		}
		// Allow parallel transfers only when they can all fit at the standard
		// decoder ceiling. Near the limit, one article may exceed its estimate.
		// Reconcile it before admitting another, so an underestimate cannot
		// turn into an entire window of excess downloads.
		reserve := max(estimate, int64(yenc.DefaultMaxSize))
		if reserve <= a.remaining-a.reserved || a.reserved == 0 {
			a.reserved += reserve
			a.mu.Unlock()
			return reserve, nil
		}
		ch := a.changed
		a.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

func (a *repairAllowance) settle(reserved int64, received int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reserved -= reserved
	a.remaining -= int64(received)
	close(a.changed)
	a.changed = make(chan struct{})
}

func (pf *postedFile) repairArticleEstimate(slot int) int64 {
	pf.mu.RLock()
	if slot >= 0 && slot < len(pf.slots) {
		s := pf.slots[slot]
		if s.known && s.end > s.begin {
			pf.mu.RUnlock()
			return s.end - s.begin
		}
	}
	pf.mu.RUnlock()
	segs := pf.file.Segments
	i := sort.Search(len(segs), func(i int) bool { return segs[i].Number >= slot+1 })
	if i < len(segs) && segs[i].Number == slot+1 && segs[i].Bytes > 0 {
		// Listed bytes typically include yEnc framing and escaping. Allow for
		// both when estimating a decoded transfer, especially for tail parts.
		n := segs[i].Bytes
		return max(1, n/2, n-n/32-512)
	}
	return max(1, pf.learnedPartSize())
}
