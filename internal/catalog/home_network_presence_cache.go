package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/store"
)

type networkMissKey struct {
	plan              [sha256.Size]byte
	alias             string
	catalogue, policy int64
}

type networkPresenceCache struct {
	mu     sync.Mutex
	misses *lru.Cache[networkMissKey, struct{}]
}

func (c *Catalog) networkPresence(ctx context.Context, plans []networkReadPlan, names []string) (map[string]core.RatingKey, error) {
	// Keep the regular Home path a single batched statement.
	var compound, regular []networkReadPlan
	for _, plan := range plans {
		if plan.cacheableKeyword() {
			compound = append(compound, plan)
		} else {
			regular = append(regular, plan)
		}
	}
	if len(compound) == 0 {
		return c.readNetworkPresence(ctx, plans, names, false)
	}
	remaining, err := c.networkPresenceCandidates(ctx, compound, names)
	if err != nil {
		return nil, err
	}
	if len(remaining) == len(names) {
		return c.readNetworkPresence(ctx, plans, names, false)
	}
	found, err := c.readNetworkPresence(ctx, regular, names, false)
	if err != nil {
		return nil, err
	}
	hits, err := c.readNetworkPresence(ctx, compound, remaining, false)
	for alias, key := range hits {
		found[alias] = max(found[alias], key)
	}
	return found, err
}

func (p networkReadPlan) cacheableKeyword() bool {
	return len(p.seeks) > 0 && !slices.ContainsFunc(p.seeks, func(seek libraryfilter.NetworkFacetSeek) bool {
		return len(seek.Keywords) == 0 || len(seek.TitleKeys) != 0
	})
}

func (c *Catalog) networkPresenceCandidates(ctx context.Context, plans []networkReadPlan, names []string) ([]string, error) {
	var terms []any
	seen := make(map[string]bool)
	for _, plan := range plans {
		for _, seek := range plan.seeks {
			for _, term := range seek.Keywords {
				if !seen[term] {
					terms = append(terms, term)
					seen[term] = true
				}
			}
		}
	}
	// A saved selector already has indexed rollups. Only draft/ad hoc
	// selectors need a reusable proof that their intersection is empty.
	var catalogue, policy int64
	var draft bool
	marks := strings.TrimSuffix(strings.Repeat("(CAST(? AS TEXT)),", len(terms)), ",")
	err := c.db.QueryRowContext(ctx,
		"WITH terms(keyword) AS (VALUES "+marks+") SELECT c.generation,p.generation,EXISTS ("+
			"SELECT 1 FROM terms t WHERE NOT EXISTS (SELECT 1 FROM network_index_keywords k WHERE k.keyword=t.keyword))"+
			" FROM network_index_presence_generation c CROSS JOIN viewer_policy_generation p WHERE c.id=1 AND p.id=1", terms...).Scan(&catalogue, &policy, &draft)
	if err != nil || !draft {
		return names, err
	}

	// Remove only the release-time bound from the index selectors. A miss
	// here proves there is no visible match even as titles air or other
	// time-dependent viewer predicates change. A hit must still pass the
	// full browse policy on every read.
	structural := slices.Clone(plans)
	var policies []networkPresencePolicy
	for i := range structural {
		plan := &structural[i]
		plan.ignoreRelease = true
		policies = append(policies, plan.cachePolicy)
	}
	query, args := networkPresenceQuery(structural, []string{""}, store.DialectOf(c.db), true)
	signature, err := json.Marshal(struct {
		Query    string
		Args     []any
		Policies []networkPresencePolicy
	}{query, args, policies})
	if err != nil {
		return names, nil
	}
	key := networkMissKey{plan: sha256.Sum256(signature), catalogue: catalogue, policy: policy}
	cache := &c.networkPresenceMemo
	cache.mu.Lock()
	if cache.misses == nil {
		cache.misses = lru.New[networkMissKey, struct{}](lru.Options[networkMissKey, struct{}]{MaxEntries: 2048})
	}
	var unknown []string
	for _, alias := range names {
		key.alias = alias
		if _, found := cache.misses.Get(key); !found {
			unknown = append(unknown, alias)
		}
	}
	cache.mu.Unlock()
	if len(unknown) == 0 {
		return nil, nil
	}
	proofs, err := c.readNetworkPresence(ctx, structural, unknown, true)
	if err != nil {
		return nil, err
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	var remaining []string
	for _, alias := range unknown {
		if proofs[alias] != 0 {
			remaining = append(remaining, alias)
			continue
		}
		key.alias = alias
		cache.misses.Add(key, struct{}{})
	}
	return remaining, nil
}

type networkPresencePolicy struct {
	Viewer, Revision int64
	Extra, Tab       []core.LibraryExclusion
	ExtraFallback    string
	TabFallback      string
}
