package plugins

import (
	"context"
	"time"
)

const (
	tcpBudgetSeconds  = 60
	maxPluginTCPDials = 64
	maxPluginTCPBytes = 16 * maxTCPBytes
)

// Keep a rolling minute of usage with one-second buckets. A bucket stays
// charged until its entire second leaves the window.
type tcpBudget struct {
	started       time.Time
	buckets       [tcpBudgetSeconds + 1]tcpBudgetBucket
	reservedBytes int
}

type tcpBudgetBucket struct {
	second int64
	dials  int
	bytes  int
}

func (b *tcpBudget) second() int64 {
	return int64(time.Since(b.started) / time.Second)
}

func (b *tcpBudget) usage(now int64) (dials, bytes int) {
	for _, bucket := range b.buckets {
		if bucket.second >= now-tcpBudgetSeconds && bucket.second <= now {
			dials += bucket.dials
			bytes += bucket.bytes
		}
	}
	return dials, bytes
}

func (b *tcpBudget) bucket(now int64) *tcpBudgetBucket {
	bucket := &b.buckets[now%int64(len(b.buckets))]
	if bucket.second != now {
		*bucket = tcpBudgetBucket{second: now}
	}
	return bucket
}

// Caller holds m.mu.
func (m *Manager) tcpBudgetLocked(id string) *tcpBudget {
	if m.tcpBudgets == nil {
		m.tcpBudgets = make(map[string]*tcpBudget)
	}
	budget := m.tcpBudgets[id]
	if budget == nil {
		budget = &tcpBudget{started: time.Now()}
		m.tcpBudgets[id] = budget
	}
	return budget
}

// Reserve capacity before blocking on I/O so concurrent calls share the
// limit. Settle with the actual bytes transferred, including partial errors.
func (h *host) reserveTCPBytes(ctx context.Context, requested, minimum int) (int, func(int)) {
	m := h.m
	m.mu.Lock()
	if ctx.Err() != nil {
		m.mu.Unlock()
		return 0, nil
	}
	budget := m.tcpBudgetLocked(h.plugin)
	_, used := budget.usage(budget.second())
	size := min(requested, maxPluginTCPBytes-used-budget.reservedBytes)
	if size < minimum {
		m.mu.Unlock()
		return 0, nil
	}
	budget.reservedBytes += size
	m.mu.Unlock()
	return size, func(n int) {
		m.mu.Lock()
		budget.reservedBytes -= size
		budget.bucket(budget.second()).bytes += n
		m.mu.Unlock()
	}
}
