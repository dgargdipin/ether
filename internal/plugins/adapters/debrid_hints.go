package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

type cacheHintCaller interface {
	Call(context.Context, string, plugins.Request) (plugins.Response, error)
	PoolStats(string) (wasm.PoolStats, bool)
}

// DebridCacheHints asks enabled plugins with debrid_cache_hints (on Play)
// or debrid_cache_hints_search (at search time) which torrents a debrid
// provider holds (POST /ether/debrid/hints).
type DebridCacheHints struct {
	mgr    cacheHintCaller
	mu     sync.Mutex
	active map[string]bool
	search map[string]bool
	now    func() time.Time
	// Search-time asks: (plugin, title key) -> reserved until; plugins
	// with an ask in flight; each plugin's last start.
	reserved map[searchHintKey]time.Time
	inFlight map[string]bool
	started  map[string]time.Time
}

type searchHintKey struct{ plugin, title string }

const (
	// searchHintReserve is how long a plugin is not asked about a title
	// again, whatever its answer was.
	searchHintReserve = 30 * time.Minute
	// searchHintSpacing is the least time between two search-time asks of
	// one plugin.
	searchHintSpacing = 5 * time.Second
	// maxSearchHintReservations bounds the reservations kept; at the bound
	// no plugin is asked about a new title until one runs out.
	maxSearchHintReservations = 4096
)

// AttachDebridCacheHints keeps the set of enabled cache-hint plugins and
// hands it to the debrid service. Disable/remove takes a plugin out at once.
func AttachDebridCacheHints(mgr *plugins.Manager, svc *debrid.Service) *DebridCacheHints {
	if mgr == nil || svc == nil {
		return nil
	}
	h := &DebridCacheHints{mgr: mgr, active: map[string]bool{}, search: map[string]bool{},
		reserved: map[searchHintKey]time.Time{}, inFlight: map[string]bool{}, started: map[string]time.Time{}}
	mgr.OnSync(func(_ context.Context, r plugins.Record) {
		h.mu.Lock()
		defer h.mu.Unlock()
		// A plugin asked at search time is not asked again at Play.
		if r.Enabled && r.Manifest.HasCapability(plugins.CapDebridCacheHints) && !r.Manifest.HasCapability(plugins.CapDebridCacheHintsSearch) {
			h.active[r.ID] = true
		} else {
			delete(h.active, r.ID)
		}
		if r.Enabled && r.Manifest.HasCapability(plugins.CapDebridCacheHintsSearch) {
			h.search[r.ID] = true
		} else {
			delete(h.search, r.ID)
		}
	})
	svc.SetCacheHinter(h)
	return h
}

// Enabled reports whether any enabled plugin declares the capability, so
// preparation can skip the hook before reading anything.
func (h *DebridCacheHints) Enabled() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.active) > 0
}

type cacheHintWire struct {
	InfoHash      string   `json:"infoHash"`
	Private       bool     `json:"private"`
	ProviderKinds []string `json:"providerKinds"`
}

// CacheHints asks every enabled hint plugin at once and hands on each answer
// that arrives before ctx ends. A plugin whose instances are all busy is
// skipped rather than waited for; errors and error statuses are ignored.
func (h *DebridCacheHints) CacheHints(ctx context.Context, cands []debrid.CacheHintCandidate, found func(map[string][]string)) {
	if h == nil || len(cands) == 0 {
		return
	}
	h.mu.Lock()
	ids := make([]string, 0, len(h.active))
	for id := range h.active {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	sort.Strings(ids)
	wire := make([]cacheHintWire, len(cands))
	for i, c := range cands {
		wire[i] = cacheHintWire{InfoHash: c.InfoHash, Private: c.Private, ProviderKinds: c.ProviderKinds}
	}
	body, err := json.Marshal(map[string]any{"candidates": wire})
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	for _, id := range ids {
		if st, ok := h.mgr.PoolStats(id); ok && poolBusy(st) {
			continue
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			h.ask(ctx, id, plugins.Request{Method: "POST", Path: "/ether/debrid/hints", Body: body, CacheHintPlay: true}, found)
		}(id)
	}
	wg.Wait()
}

// ask makes one hint call and hands on its answer, hashes in lower case.
// It returns the call's error.
func (h *DebridCacheHints) ask(ctx context.Context, id string, req plugins.Request, found func(map[string][]string)) error {
	resp, err := h.mgr.Call(ctx, id, req)
	if err != nil || ctx.Err() != nil || resp.Status < 200 || resp.Status >= 300 {
		return err
	}
	var out struct {
		Cached map[string][]string `json:"cached"`
	}
	if json.Unmarshal(resp.Body, &out) != nil || len(out.Cached) == 0 {
		return nil
	}
	answer := make(map[string][]string, len(out.Cached))
	for hash, kinds := range out.Cached {
		hash = strings.ToLower(hash)
		answer[hash] = append(answer[hash], kinds...)
	}
	found(answer)
	return nil
}

// SearchReady reports whether SearchCacheHints would ask any plugin about
// key now (claimSearch), without claiming one.
func (h *DebridCacheHints) SearchReady(key string) bool {
	return h != nil && len(h.claimSearch(key, false)) > 0
}

// SearchCacheHints asks every enabled plugin with debrid_cache_hints_search
// at once, in the search mode (the caller's remaining time as deadline), and
// hands on each answer that arrives before ctx ends. A plugin is asked
// about a title (key) once in searchHintReserve, whatever it answers; a
// plugin with an ask in flight, one started within searchHintSpacing, or
// one whose instances are all busy is skipped at once and nothing is
// reserved for it; so is one that turns out busy when called (its handler
// never ran). A search whose purpose charges (core.CacheHintSearchPurpose:
// warm-up, availability) asks only with a quota-bearing background budget
// and pays for each plugin's ask from it once the plugin is claimed: a
// plugin the budget denies is released as if never claimed, and the unit
// of an ask that never started (the plugin busy) is handed back through
// core.SettleBackground (the availability budget keeps it spent).
func (h *DebridCacheHints) SearchCacheHints(ctx context.Context, key string, cands []debrid.CacheHintCandidate, found func(map[string][]string)) {
	// Keep must not claim a plugin or title reservation needed by Play.
	if core.KeepWork(ctx) || core.IndexerPurpose(ctx) == core.IndexerPurposeKeep {
		return
	}
	_, charged := core.CacheHintSearchPurpose(ctx)
	if h == nil || key == "" || len(cands) == 0 || (charged && !core.HasQuotaBudget(ctx)) {
		return
	}
	wire := make([]cacheHintWire, len(cands))
	for i, c := range cands {
		wire[i] = cacheHintWire{InfoHash: c.InfoHash, Private: c.Private, ProviderKinds: c.ProviderKinds}
	}
	body, err := json.Marshal(map[string]any{"candidates": wire})
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	for _, id := range h.claimSearch(key, true) {
		if charged && core.SpendBackground(ctx, "debrid", id, 1) != nil {
			h.releaseSearch(id, key)
			continue
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			err := h.ask(ctx, id, plugins.Request{Method: "POST", Path: "/ether/debrid/hints", Body: body, CacheHintSearch: true}, found)
			// Either the whole claim goes or only the in-flight mark, never
			// both: a later endSearch could end a newer claim.
			if errors.Is(err, plugins.ErrBusy) {
				if charged {
					// The unused unit is handed back, but the
					// availability budget settles only bytes: there the
					// request unit stays spent.
					core.SettleBackground(ctx, "debrid", id, 1, 0)
				}
				h.releaseSearch(id, key)
			} else {
				h.endSearch(id)
			}
		}(id)
	}
	wg.Wait()
}

// claimSearch returns the search plugins that may be asked about key now:
// not asked about it within searchHintReserve, not asking, none started
// within searchHintSpacing, the pool not busy, and room for its
// reservation. With claim, each is marked reserved, in flight and started
// under the same lock.
func (h *DebridCacheHints) claimSearch(key string, claim bool) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if h.now != nil {
		now = h.now()
	}
	if len(h.reserved) >= maxSearchHintReservations {
		for old, until := range h.reserved {
			if !now.Before(until) {
				delete(h.reserved, old)
			}
		}
	}
	var ids []string
	for id := range h.search {
		k := searchHintKey{id, key}
		if now.Before(h.reserved[k]) || h.inFlight[id] || now.Sub(h.started[id]) < searchHintSpacing || len(h.reserved) >= maxSearchHintReservations {
			continue
		}
		if st, ok := h.mgr.PoolStats(id); ok && poolBusy(st) {
			continue
		}
		if claim {
			h.reserved[k] = now.Add(searchHintReserve)
			h.inFlight[id], h.started[id] = true, now
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (h *DebridCacheHints) endSearch(id string) {
	h.mu.Lock()
	delete(h.inFlight, id)
	h.mu.Unlock()
}

// releaseSearch takes back claimSearch's claim on key for id. Its previous
// start was at least searchHintSpacing ago, so forgetting it changes
// nothing.
func (h *DebridCacheHints) releaseSearch(id, key string) {
	h.mu.Lock()
	delete(h.reserved, searchHintKey{id, key})
	delete(h.inFlight, id)
	delete(h.started, id)
	h.mu.Unlock()
}

// poolBusy reports a pool with no free or buildable instance, or a queue.
func poolBusy(st wasm.PoolStats) bool {
	return st.Size > 0 && (st.Waiting > 0 || (st.Idle == 0 && st.InUse+st.Building >= st.Size))
}
