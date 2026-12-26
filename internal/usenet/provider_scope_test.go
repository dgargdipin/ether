package usenet

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// The scope names the article stores, not the accounts reaching them.
func TestProviderScopeNamesTheArticleStores(t *testing.T) {
	a := config.UsenetProvider{ID: "a", Name: "A", Host: "news.a.example", Port: 563, Username: "u", Password: "p", Connections: 20, Enabled: true}
	b := config.UsenetProvider{ID: "b", Name: "B", Host: "news.b.example", Port: 563, Enabled: true, Backfill: true}
	base := ProviderScope([]config.UsenetProvider{a, b})
	with := func(f func(*config.UsenetProvider)) []config.UsenetProvider {
		c := a
		f(&c)
		return []config.UsenetProvider{c, b}
	}
	for _, tc := range []struct {
		name      string
		providers []config.UsenetProvider
		same      bool
	}{
		{"reordered", []config.UsenetProvider{b, a}, true},
		{"port", with(func(p *config.UsenetProvider) { p.Port = 443 }), true},
		{"credentials and connections", with(func(p *config.UsenetProvider) { p.Username, p.Password, p.Connections = "x", "y", 5 }), true},
		{"name, id and priority", with(func(p *config.UsenetProvider) { p.ID, p.Name, p.Priority = "z", "Z", 3 }), true},
		{"host case and spaces", with(func(p *config.UsenetProvider) { p.Host = " NEWS.A.example " }), true},
		{"backbone unknown is the host", with(func(p *config.UsenetProvider) { p.Backbone = "Unknown" }), true},
		{"a disabled provider", append(with(func(*config.UsenetProvider) {}), config.UsenetProvider{Host: "news.c.example"}), true},
		{"a provider without a host", append(with(func(*config.UsenetProvider) {}), config.UsenetProvider{Enabled: true}), true},
		{"a provider with a blank host", append(with(func(*config.UsenetProvider) {}), config.UsenetProvider{Host: "  ", Enabled: true}), true},
		{"a blank host with a backbone", append(with(func(*config.UsenetProvider) {}), config.UsenetProvider{Host: " ", Backbone: "Omicron", Enabled: true}), true},
		{"a second account on the same host", append(with(func(*config.UsenetProvider) {}), config.UsenetProvider{ID: "a2", Host: "news.a.example", Enabled: true}), true},
		{"another host", with(func(p *config.UsenetProvider) { p.Host = "news.c.example" }), false},
		{"a backbone", with(func(p *config.UsenetProvider) { p.Backbone = "Omicron" }), false},
		{"backfill removed", []config.UsenetProvider{a}, false},
		{"backfill disabled", []config.UsenetProvider{a, func() config.UsenetProvider { c := b; c.Enabled = false; return c }()}, false},
	} {
		if got := ProviderScope(tc.providers); (got == base) != tc.same || got == "" {
			t.Errorf("%s: scope %q, base %q, want same=%v", tc.name, got, base, tc.same)
		}
	}
	// Two accounts on one backbone are one store.
	x := config.UsenetProvider{Host: "news.x.example", Backbone: "Omicron", Enabled: true}
	y := config.UsenetProvider{Host: "news.y.example", Backbone: " omicron ", Enabled: true}
	if ProviderScope([]config.UsenetProvider{x}) != ProviderScope([]config.UsenetProvider{x, y}) {
		t.Error("two resellers of one backbone changed the scope")
	}
	if ProviderScope(nil) != "" {
		t.Error("no providers has a scope")
	}
}

// The fetcher reports its providers' scope and follows an update.
func TestFetcherScopeFollowsUpdates(t *testing.T) {
	a := config.UsenetProvider{ID: "a", Host: "127.0.0.1", Port: 1, Enabled: true, Connections: 1}
	f := New([]config.UsenetProvider{a}, Options{})
	defer f.Close()
	if got, locked := f.Scope(); got != ProviderScope([]config.UsenetProvider{a}) || locked {
		t.Fatalf("scope %q locked %v", got, locked)
	}
	f.pools[0].brk.authFailure(&ProtocolError{Code: 481, Msg: "authentication failed"})
	if got, locked := f.Scope(); got != ProviderScope([]config.UsenetProvider{a}) || !locked {
		t.Fatalf("during a lockout: scope %q locked %v", got, locked)
	}
	b := a
	b.Backbone = "Omicron"
	f.Update([]config.UsenetProvider{b})
	if got, _ := f.Scope(); got != ProviderScope([]config.UsenetProvider{b}) {
		t.Fatalf("scope after a backbone edit %q", got)
	}
}

// A provider without a host is no article store: the fetcher opens no pool
// for it, as the scope leaves it out.
func TestFetcherSkipsBlankHosts(t *testing.T) {
	a := config.UsenetProvider{ID: "a", Host: "127.0.0.1", Port: 1, Enabled: true, Connections: 1}
	for _, blank := range []config.UsenetProvider{
		{ID: "empty", Enabled: true, Connections: 1},
		{ID: "spaces", Host: "  ", Enabled: true, Connections: 1},
		{ID: "spaces with a backbone", Host: " ", Backbone: "Omicron", Enabled: true, Connections: 1},
	} {
		f := New([]config.UsenetProvider{a, blank}, Options{})
		pools := len(f.pools)
		scope, _ := f.Scope()
		f.Close()
		if pools != 1 || scope != ProviderScope([]config.UsenetProvider{a}) {
			t.Errorf("%s: %d pools, scope %q", blank.ID, pools, scope)
		}
	}
}
