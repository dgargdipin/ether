package debrid

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// The registry and the config kind list must never drift apart: every
// config kind has a factory, label and console metadata, and vice versa.
func TestRegistryMatchesConfigKinds(t *testing.T) {
	infos := KindInfos()
	if len(infos) != len(config.DebridKinds) {
		t.Fatalf("registry has %d kinds, config has %d", len(infos), len(config.DebridKinds))
	}
	for i, kind := range config.DebridKinds {
		if infos[i].Kind != kind {
			t.Fatalf("kind %d: registry %q, config %q", i, infos[i].Kind, kind)
		}
		if infos[i].Label == "" || infos[i].Blurb == "" {
			t.Fatalf("kind %q missing label/blurb", kind)
		}
		if !infos[i].Allowed {
			t.Fatalf("kind %q not allowed by default", kind)
		}
		if _, ok := LookupKind(kind); !ok {
			t.Fatalf("LookupKind(%q) failed", kind)
		}
		if label, ok := kindLabel(kind); !ok || label != infos[i].Label {
			t.Fatalf("kindLabel(%q) = %q, %v", kind, label, ok)
		}
	}
}

// The operator-policy hook defaults to allowing everything and, when
// installed, blocks construction of disallowed kinds while leaving the
// others untouched.
func TestKindAllowlistHook(t *testing.T) {
	for _, kind := range config.DebridKinds {
		if !config.DebridKindAllowed(kind) || !KindAllowed(kind) {
			t.Fatalf("kind %q disallowed by default", kind)
		}
	}
	config.SetDebridKindAllowedFunc(func(kind string) bool { return kind != config.DebridRealDebrid })
	defer config.SetDebridKindAllowedFunc(nil)

	if KindAllowed(config.DebridRealDebrid) {
		t.Fatal("realdebrid still allowed")
	}
	if _, err := NewProvider(config.DebridProvider{Kind: config.DebridRealDebrid, APIKey: "k"}, ProviderOptions{}); err == nil {
		t.Fatal("disallowed kind constructed")
	}
	if _, err := NewProvider(config.DebridProvider{Kind: config.DebridTorBox, APIKey: "k"}, ProviderOptions{}); err != nil {
		t.Fatalf("allowed kind refused: %v", err)
	}
	for _, info := range KindInfos() {
		if info.Kind == config.DebridRealDebrid && info.Allowed {
			t.Fatal("KindInfos reports disallowed kind as allowed")
		}
		if info.Kind == config.DebridTorBox && !info.Allowed {
			t.Fatal("KindInfos reports allowed kind as disallowed")
		}
	}
}

// Debridge cannot be constructed without an endpoint, and its token is
// still mandatory.
func TestDebridgeNeedsBaseURL(t *testing.T) {
	if _, err := NewProvider(config.DebridProvider{Kind: config.DebridDebridge, APIKey: "k"}, ProviderOptions{}); err == nil {
		t.Fatal("debridge without base URL constructed")
	}
	p, err := NewProvider(config.DebridProvider{Kind: config.DebridDebridge, APIKey: "k", BaseURL: "https://db.example"}, ProviderOptions{})
	if err != nil || p.Kind() != "debridge" {
		t.Fatalf("debridge with base URL: %v", err)
	}
	if _, err := NewProvider(config.DebridProvider{Kind: config.DebridDebridge, BaseURL: "https://db.example"}, ProviderOptions{}); !errors.Is(err, ErrAuth) {
		t.Fatalf("debridge without key: %v", err)
	}
}

func TestVerdictOf(t *testing.T) {
	res := map[string]bool{"ab": true, "cd": false}
	if VerdictOf(res, "AB") != CacheCached || VerdictOf(res, "cd") != CacheNotCached || VerdictOf(res, "ef") != CacheUnknown {
		t.Fatal("tri-state read wrong")
	}
	if !errors.Is(ErrTransient, ErrTransient) {
		t.Fatal("ErrTransient identity")
	}
}
