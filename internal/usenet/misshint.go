package usenet

import (
	"github.com/braedonsaunders/ether/internal/core"
)

// Per-file miss hints order repeated misses behind tier peers. Evidence that
// a provider lacks the whole file also moves it behind other tiers in its
// account class. Every provider remains in the missing-article fallback.
func samePoolTier(a, b *pool, balanced bool) bool {
	return a.cfg.Backfill == b.cfg.Backfill &&
		((balanced && !a.cfg.Backfill) || a.cfg.Priority == b.cfg.Priority)
}

// demoteMissed keeps configured account boundaries while reordering providers
// within a tier for ordinary misses and across tiers for a whole-file miss.
func demoteMissed(h *core.ProviderMissHint, pools []*pool, balanced bool) []*pool {
	if h == nil || len(pools) < 2 {
		return pools
	}
	demoted := make([]bool, len(pools))
	moved := false
	for i, p := range pools {
		demoted[i] = h.Demoted(p.key)
		moved = moved || demoted[i]
	}
	if !moved {
		return pools
	}
	out := make([]*pool, 0, len(pools))
	for start := 0; start < len(pools); {
		end := start + 1
		for end < len(pools) && samePoolTier(pools[start], pools[end], balanced) && pools[start].cfg.Metered == pools[end].cfg.Metered {
			end++
		}
		for _, late := range []bool{false, true} {
			for i := start; i < end; i++ {
				if demoted[i] == late {
					out = append(out, pools[i])
				}
			}
		}
		start = end
	}
	// Preserve the position of each regular, backfill and metered run. Within
	// it, keep relative order while moving whole-file misses to the end.
	for start := 0; start < len(out); {
		end := start + 1
		cfg := out[start].cfg
		for end < len(out) && out[end].cfg.Backfill == cfg.Backfill && out[end].cfg.Metered == cfg.Metered {
			end++
		}
		late := make([]*pool, 0, end-start)
		at := start
		for _, p := range out[start:end] {
			if h.LacksWholeFile(p.key) {
				late = append(late, p)
			} else {
				out[at] = p
				at++
			}
		}
		copy(out[at:end], late)
		start = end
	}
	return out
}
