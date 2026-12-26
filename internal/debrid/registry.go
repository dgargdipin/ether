package debrid

import (
	"fmt"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/config"
)

// Capabilities describes what a provider kind can do, for the console and
// for callers choosing a strategy without probing with real traffic.
type Capabilities struct {
	// BulkCacheCheck: CheckCached answers for many hashes at once.
	BulkCacheCheck bool `json:"bulkCacheCheck"`
	// TorrentList: Find can locate a torrent already on the account.
	TorrentList bool `json:"torrentList"`
	// CacheVerdicts: CheckCached can answer "unknown" per hash (a hash
	// missing from its result map) and may attach a per-hash TTL via
	// checkCachedVerdicts.
	CacheVerdicts bool `json:"cacheVerdicts,omitempty"`
	// CachedPlaybackOnly: Ether can stream cached files but cannot start downloads.
	CachedPlaybackOnly bool `json:"cachedPlaybackOnly,omitempty"`
}

// KindInfo is one registered debrid provider kind: everything the
// factory, the console and validation need to know about a service.
// Blurb is an English source string; the console translates the blurbs
// it knows and shows this text for kinds it does not.
type KindInfo struct {
	Kind           string       `json:"kind"`
	Label          string       `json:"label"`
	DefaultBaseURL string       `json:"defaultBaseUrl,omitempty"`
	TokenURL       string       `json:"tokenUrl,omitempty"`
	Blurb          string       `json:"blurb,omitempty"`
	Capabilities   Capabilities `json:"capabilities"`
	// NeedsBaseURL: the kind runs against an operator-chosen endpoint,
	// so DebridProvider.BaseURL is shown in the console and required
	// before the provider can be constructed.
	NeedsBaseURL bool `json:"needsBaseUrl,omitempty"`
	// Allowed mirrors config.DebridKindAllowed at listing time. A policy
	// layer may disallow kinds; the console uses this to avoid offering
	// kinds the server would refuse to construct.
	Allowed bool `json:"allowed"`

	factory func(cfg config.DebridProvider, opts ProviderOptions) (Provider, error)
}

var (
	kindsMu sync.RWMutex
	kinds   []KindInfo // registration order is display order
)

// RegisterKind adds a provider kind. It panics on a duplicate or
// incomplete registration: those are build-time mistakes, not runtime
// states. Built-in kinds register from this file's init; a downstream
// build can register its own kind the same way and immediately get
// factory dispatch, validation-visible labels and a console entry.
func RegisterKind(info KindInfo) {
	if info.Kind == "" || info.Label == "" || info.factory == nil {
		panic("debrid: RegisterKind requires kind, label and factory")
	}
	kindsMu.Lock()
	defer kindsMu.Unlock()
	for _, k := range kinds {
		if k.Kind == info.Kind {
			panic("debrid: duplicate provider kind " + info.Kind)
		}
	}
	kinds = append(kinds, info)
}

// KindInfos lists the registered kinds in registration order.
func KindInfos() []KindInfo {
	kindsMu.RLock()
	defer kindsMu.RUnlock()
	out := make([]KindInfo, len(kinds))
	for i, k := range kinds {
		k.factory = nil
		k.Allowed = config.DebridKindAllowed(k.Kind)
		out[i] = k
	}
	return out
}

// LookupKind returns the registered info for kind.
func LookupKind(kind string) (KindInfo, bool) {
	kindsMu.RLock()
	defer kindsMu.RUnlock()
	for _, k := range kinds {
		if k.Kind == kind {
			k.Allowed = config.DebridKindAllowed(k.Kind)
			return k, true
		}
	}
	return KindInfo{}, false
}

// KindAllowed reports whether kind may be constructed: registered and
// not excluded by an operator policy (config.DebridKindAllowed).
func KindAllowed(kind string) bool {
	_, ok := LookupKind(kind)
	return ok && config.DebridKindAllowed(kind)
}

func simpleFactory(build func(key string, opts ProviderOptions) Provider) func(config.DebridProvider, ProviderOptions) (Provider, error) {
	return func(cfg config.DebridProvider, opts ProviderOptions) (Provider, error) {
		return build(cfg.APIKey, opts), nil
	}
}

func init() {
	RegisterKind(KindInfo{
		DefaultBaseURL: realDebridBase,
		Kind:           config.DebridRealDebrid, Label: "Real-Debrid",
		TokenURL:     "https://real-debrid.com/apitoken",
		Blurb:        "Stream torrents Real-Debrid already has.",
		Capabilities: Capabilities{TorrentList: true},
		factory:      simpleFactory(func(key string, opts ProviderOptions) Provider { return newRealDebrid(key, opts) }),
	})
	RegisterKind(KindInfo{
		DefaultBaseURL: torBoxBase,
		Kind:           config.DebridTorBox, Label: "TorBox",
		TokenURL:     "https://torbox.app/settings",
		Blurb:        "Stream torrents TorBox already has.",
		Capabilities: Capabilities{BulkCacheCheck: true, TorrentList: true},
		factory:      simpleFactory(func(key string, opts ProviderOptions) Provider { return newTorBox(key, opts) }),
	})
	RegisterKind(KindInfo{
		DefaultBaseURL: torrinBase,
		Kind:           config.DebridTorrin, Label: "Torrin",
		TokenURL:     "https://torrin.app/app/settings",
		Blurb:        "Stream torrents Torrin already has.",
		Capabilities: Capabilities{BulkCacheCheck: true, TorrentList: true},
		factory:      simpleFactory(func(key string, opts ProviderOptions) Provider { return newTorrin(key, opts) }),
	})
	RegisterKind(KindInfo{
		DefaultBaseURL: allDebridBase,
		Kind:           config.DebridAllDebrid, Label: "AllDebrid",
		TokenURL:     "https://alldebrid.com/apikeys",
		Blurb:        "Stream torrents AllDebrid already has.",
		Capabilities: Capabilities{TorrentList: true},
		factory:      simpleFactory(func(key string, opts ProviderOptions) Provider { return newAllDebrid(key, opts) }),
	})
	RegisterKind(KindInfo{
		DefaultBaseURL: premiumizeBase,
		Kind:           config.DebridPremiumize, Label: "Premiumize",
		TokenURL:     "https://www.premiumize.me/account",
		Blurb:        "Stream torrents Premiumize already has.",
		Capabilities: Capabilities{BulkCacheCheck: true},
		factory:      simpleFactory(func(key string, opts ProviderOptions) Provider { return newPremiumize(key, opts) }),
	})
	RegisterKind(KindInfo{
		DefaultBaseURL: debridLinkBase,
		Kind:           config.DebridDebridLink, Label: "Debrid-Link",
		TokenURL:     "https://debrid-link.com/webapp/apikey",
		Blurb:        "Stream torrents Debrid-Link already has.",
		Capabilities: Capabilities{TorrentList: true},
		factory:      simpleFactory(func(key string, opts ProviderOptions) Provider { return newDebridLink(key, opts) }),
	})
	RegisterKind(KindInfo{
		DefaultBaseURL: offcloudBase,
		Kind:           config.DebridOffcloud, Label: "Offcloud",
		TokenURL:     "https://offcloud.com/#/account",
		Blurb:        "Stream torrents Offcloud already has.",
		Capabilities: Capabilities{BulkCacheCheck: true, TorrentList: true},
		factory:      simpleFactory(func(key string, opts ProviderOptions) Provider { return newOffcloud(key, opts) }),
	})
	RegisterKind(KindInfo{
		Kind: config.DebridDebridge, Label: "Debridge",
		Blurb:        "Stream torrents Debridge already has.",
		Capabilities: Capabilities{BulkCacheCheck: true, CacheVerdicts: true},
		NeedsBaseURL: true,
		factory: func(cfg config.DebridProvider, opts ProviderOptions) (Provider, error) {
			if base := strings.TrimSpace(cfg.BaseURL); base != "" {
				opts.BaseURL = base
			}
			if strings.TrimSpace(opts.BaseURL) == "" {
				return nil, fmt.Errorf("debrid provider %q needs a base URL", displayName(cfg))
			}
			return newDebridge(cfg.APIKey, opts), nil
		},
	})
	RegisterKind(KindInfo{
		DefaultBaseURL: easyDebridBase,
		Kind:           config.DebridEasyDebrid, Label: "EasyDebrid",
		TokenURL:     "https://easydebrid.com/dashboard",
		Blurb:        "Stream torrents EasyDebrid already has.",
		Capabilities: Capabilities{BulkCacheCheck: true, CacheVerdicts: true, CachedPlaybackOnly: true},
		factory:      simpleFactory(func(key string, opts ProviderOptions) Provider { return newEasyDebrid(key, opts) }),
	})
	RegisterKind(KindInfo{
		DefaultBaseURL: debriderBase,
		Kind:           config.DebridDebrider, Label: "Debrider",
		TokenURL:     "https://debrider.app/auth/login",
		Blurb:        "Stream torrents Debrider already has.",
		Capabilities: Capabilities{BulkCacheCheck: true, CacheVerdicts: true, CachedPlaybackOnly: true},
		factory:      simpleFactory(func(key string, opts ProviderOptions) Provider { return newDebrider(key, opts) }),
	})
}
