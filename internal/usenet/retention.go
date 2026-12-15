package usenet

import (
	"slices"
	"sync"
	"time"
)

// Retention routing. Ether has no configured retention per provider, so it
// learns one from what each provider actually serves: the oldest post it
// delivered an article of (the floor), and posts older than that floor that
// it lacked entirely (every article asked 430, none delivered; see
// core.ProviderMissHint.WholeFileMiss). Once two such posts sit above the
// floor, a post at least as old as the younger of them is taken to be past
// the provider's retention, and route asks the other providers first.
//
// This only orders providers. A provider past its learned retention is still
// asked before any article counts as missing, and backup (backfill) accounts
// are never moved ahead of primaries. A takedown (DMCA) can look like a
// whole-post miss; it then costs nothing worse than asking another provider
// first, and the next old article the provider does deliver raises the floor
// above the false evidence and drops it.

const (
	// retentionMissFiles is how many whole-post misses above the floor
	// establish a retention limit.
	retentionMissFiles = 2
	// retentionMissKeep bounds the youngest whole-post misses kept.
	retentionMissKeep = 8
	// retentionMargin keeps posts within a day of the oldest delivered one
	// in normal order.
	retentionMargin = 24 * time.Hour
)

type retentionModel struct {
	mu     sync.Mutex
	floor  time.Duration   // oldest post age delivered (age when delivered)
	misses []time.Duration // whole-post miss ages above floor, ascending
}

// postAge is how old a post dated postedAt is now; zero when unknown.
func postAge(postedAt time.Time) time.Duration {
	if postedAt.IsZero() {
		return 0
	}
	return max(time.Since(postedAt), 0)
}

// noteHit records a delivered article of a post of age.
func (m *retentionModel) noteHit(age time.Duration) {
	if age <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if age <= m.floor {
		return
	}
	m.floor = age
	// Misses younger than something the provider served were not retention.
	keep := m.misses[:0]
	for _, a := range m.misses {
		if a > m.floor+retentionMargin {
			keep = append(keep, a)
		}
	}
	m.misses = keep
}

// noteWholeMiss records a post of age the provider lacked entirely.
func (m *retentionModel) noteWholeMiss(age time.Duration) {
	if age <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if age <= m.floor+retentionMargin {
		return
	}
	i, _ := slices.BinarySearch(m.misses, age)
	m.misses = slices.Insert(m.misses, i, age)
	if len(m.misses) > retentionMissKeep {
		m.misses = m.misses[:retentionMissKeep]
	}
}

// lacks reports whether a post of age is past the provider's learned
// retention.
func (m *retentionModel) lacks(age time.Duration) bool {
	if age <= 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.misses) >= retentionMissFiles &&
		age >= m.misses[retentionMissFiles-1] && age > m.floor+retentionMargin
}

// learned returns the learned retention limit (zero when none).
func (m *retentionModel) learned() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.misses) < retentionMissFiles {
		return 0
	}
	return m.misses[retentionMissFiles-1]
}

// demoteBeyondRetention returns pools with the providers past their learned
// retention for a post of age moved behind the others of the same kind
// (primaries stay ahead of backfill accounts), and how many moved. pools is
// returned as is when nothing moves.
func demoteBeyondRetention(age time.Duration, pools []*pool) ([]*pool, int) {
	if age <= 0 || len(pools) < 2 {
		return pools, 0
	}
	lacks := make([]bool, len(pools))
	n := 0
	for i, p := range pools {
		lacks[i] = p.retention.lacks(age)
		if lacks[i] {
			n++
		}
	}
	if n == 0 {
		return pools, 0
	}
	out := make([]*pool, 0, len(pools))
	moved := 0
	for start := 0; start < len(pools); {
		end := start + 1
		for end < len(pools) && pools[end].cfg.Backfill == pools[start].cfg.Backfill {
			end++
		}
		late := 0
		for _, behind := range []bool{false, true} {
			for i := start; i < end; i++ {
				if lacks[i] != behind {
					continue
				}
				if behind && len(out) != i {
					// Counted only when a provider actually changed place.
					late++
				}
				out = append(out, pools[i])
			}
		}
		moved += late
		start = end
	}
	if moved == 0 {
		return pools, 0
	}
	return out, moved
}

// retentionAvoided counts the providers in lacking that the provider order
// without retention routing (ordered) would have asked before served, and
// that this request never asked nor already knew to lack the article (known
// pool keys): each is a 430 round trip saved.
func retentionAvoided(ordered, lacking, asked []*pool, known []string, served *pool) int {
	at := slices.Index(ordered, served)
	n := 0
	for _, p := range lacking {
		if p == served || slices.Contains(asked, p) || slices.Contains(known, p.key) {
			continue
		}
		if i := slices.Index(ordered, p); i >= 0 && (at < 0 || i < at) {
			n++
		}
	}
	return n
}
