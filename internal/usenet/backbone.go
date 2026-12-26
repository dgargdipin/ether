package usenet

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

// backbone is the provider's article store name, normalized; "" when the
// account is not grouped with others.
func (p *pool) backbone() string {
	if name := p.backboneName.Load(); name != nil {
		return *name
	}
	return ""
}

// setBackbone sets the live backbone name. Safe while the pool serves.
func (p *pool) setBackbone(name string) {
	name = normBackbone(name)
	p.backboneName.Store(&name)
}

func normBackbone(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "unknown" {
		return ""
	}
	return name
}

// ProviderScope names the article stores of the enabled providers, backfill
// included: each one's backbone, else its host. Ports, names, priorities,
// connections and credentials do not change which articles exist.
func ProviderScope(providers []config.UsenetProvider) string {
	var stores []string
	for _, p := range providers {
		if !usable(p) {
			continue
		}
		stores = append(stores, cmp.Or(normBackbone(p.Backbone), strings.ToLower(strings.TrimSpace(p.Host))))
	}
	if len(stores) == 0 {
		return ""
	}
	slices.Sort(stores)
	sum := sha256.Sum256([]byte(strings.Join(slices.Compact(stores), "\n")))
	return hex.EncodeToString(sum[:8])
}

// usable reports whether a configured provider is an article store the
// fetcher opens: enabled, with a host.
func usable(p config.UsenetProvider) bool {
	return p.Enabled && strings.TrimSpace(p.Host) != ""
}

// Scope is ProviderScope of the configured providers; locked reports a
// provider in a credential lockout, when an article check proves nothing
// about the whole set.
func (f *Fetcher) Scope() (scope string, locked bool) {
	if f == nil {
		return "", false
	}
	f.mu.RLock()
	pools, scope := f.pools, f.scope
	f.mu.RUnlock()
	for _, p := range pools {
		if p.brk.authDisabled() != nil {
			return scope, true
		}
	}
	return scope, false
}

// sameIgnoringBackbone reports whether a and b differ at most in Backbone.
// The name only steers which accounts are asked, so editing it keeps the
// pool and its warm connections instead of rebuilding the provider.
func sameIgnoringBackbone(a, b config.UsenetProvider) bool {
	a.Backbone = b.Backbone
	return a == b
}

// noteMissing records that p answered "no such article" for id, and that
// every other enabled account on p's backbone did too: accounts sharing an
// article store give the same answer, so asking them again only costs a
// round trip (often a full connection's worth of latency per segment of an
// old post). It returns the keys of those other accounts.
//
// Only a real 430/451 goes through here. A corrupt copy or a slot mismatch
// is specific to one server's reply and is not shared.
func (f *Fetcher) noteMissing(id string, p *pool) []string {
	f.misses.add(id, p.key)
	b := p.backbone()
	if b == "" {
		return nil
	}
	f.mu.RLock()
	pools := f.pools
	f.mu.RUnlock()
	var same []string
	for _, o := range pools {
		if o != p && o.backbone() == b {
			f.misses.add(id, o.key)
			same = append(same, o.key)
		}
	}
	return same
}
