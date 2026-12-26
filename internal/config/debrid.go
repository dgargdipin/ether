package config

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

type DebridKindPolicyError struct {
	Index int
	Kind  string
}

func (e *DebridKindPolicyError) Field() string {
	return fmt.Sprintf("debrid.providers[%d].kind", e.Index)
}

func (e *DebridKindPolicyError) Error() string {
	return fmt.Sprintf("debrid provider kind %q is not allowed by operator policy", e.Kind)
}

// Debrid kinds (DebridProvider.Kind).
const (
	DebridRealDebrid = "realdebrid"
	DebridTorBox     = "torbox"
	DebridTorrin     = "torrin"
	DebridAllDebrid  = "alldebrid"
	DebridPremiumize = "premiumize"
	DebridDebridLink = "debridlink"
	DebridOffcloud   = "offcloud"
	DebridDebridge   = "debridge"
	DebridEasyDebrid = "easydebrid"
	DebridDebrider   = "debrider"
)

// DebridKinds lists the supported debrid services.
var DebridKinds = []string{DebridRealDebrid, DebridTorBox, DebridTorrin, DebridAllDebrid, DebridPremiumize, DebridDebridLink, DebridOffcloud, DebridDebridge, DebridEasyDebrid, DebridDebrider}

// debridKindAllowedFn is the operator-policy hook for debrid provider
// kinds. Nil (the default) allows every registered kind. A policy layer
// may install an allowlist with SetDebridKindAllowedFunc; construction of
// a disallowed provider then fails like an unknown kind, so a saved
// account of that kind simply never serves.
var debridKindAllowedFn atomic.Pointer[func(string) bool]

// SetDebridKindAllowedFunc installs the debrid-kind allowlist hook.
// Passing nil restores the default (all kinds allowed).
func SetDebridKindAllowedFunc(f func(kind string) bool) {
	if f == nil {
		debridKindAllowedFn.Store(nil)
		return
	}
	debridKindAllowedFn.Store(&f)
}

// DebridKindAllowed reports whether kind may be used. Every kind is
// allowed until an operator policy installs a hook.
func DebridKindAllowed(kind string) bool {
	f := debridKindAllowedFn.Load()
	return f == nil || (*f)(kind)
}

// Debrid configures owner-supplied debrid accounts. Torrent releases from
// Torznab indexers are added to a debrid service that already holds them
// and streamed over HTTPS range requests; nothing is downloaded locally.
type Debrid struct {
	Providers []DebridProvider `json:"providers"`
	// CachedOnly accepts a torrent only when a provider can serve it
	// instantly. When false, an uncached torrent is left on the account to
	// download and the release is skipped for now; playback never waits.
	CachedOnly bool `json:"cachedOnly"`
	// RemoveUncached deletes torrents Ether added that turned out not to be
	// cached, keeping the owner's account clean (CachedOnly only).
	RemoveUncached bool `json:"removeUncached"`
	// ChunkBytes explicitly caps an HTTP range request. At zero, ordinary
	// demand uses up to 8 MiB, sequential read-ahead and slow-host seeks can
	// reach 64 MiB, and bulk ranges can reach 128 MiB.
	ChunkBytes int64 `json:"chunkBytes,omitempty"`
	// ReadAheadChunks fixes the sequential read-ahead window in chunks
	// (0 = adaptive to measured throughput; negative disables read-ahead).
	ReadAheadChunks int `json:"readAheadChunks,omitempty"`
	// MaxConnections caps concurrent debrid media range requests (0 = 4).
	MaxConnections int `json:"maxConnections,omitempty"`
	// UserIP is the viewer's public address, sent to providers that choose a
	// CDN edge from it (TorBox's user_ip). Set it when clients reach Ether over
	// a private overlay such as Tailscale: the request's source address is then
	// the overlay's CGNAT address, which no provider can route by.
	UserIP string `json:"userIp,omitempty"`
	// DirectToClient lets a frontend answer an authorised direct-play range
	// read with the provider's own file URL, so the bytes travel provider ->
	// player instead of through Ether. Off by default: it discloses a signed
	// provider link to the client and makes the provider see the client's
	// address.
	DirectToClient bool `json:"directToClient,omitempty"`
	// RealDebridAddSpacingSeconds spaces mutations of Real-Debrid's add
	// endpoint per account (0 = 20 seconds, capped at 5 minutes). Reads are
	// never delayed by it.
	RealDebridAddSpacingSeconds int `json:"realDebridAddSpacingSeconds,omitempty"`
	// RealDebridSkipAddNames is an owner-kept list of text that Real-Debrid
	// declines in a release name. A release whose name contains an entry is
	// not added to a Real-Debrid account; the next account is tried instead.
	// If an entry contains an uppercase letter, its text must match exactly.
	// Otherwise, both strings are lowercased before matching. Torrents
	// already on the account are unaffected. Empty (the default) checks
	// nothing.
	RealDebridSkipAddNames []string `json:"realDebridSkipAddNames,omitempty"`
}

// Bounds of Debrid.RealDebridSkipAddNames.
const (
	RealDebridSkipAddNamesMax    = 32
	RealDebridSkipAddNameMaxRune = 64
)

// RealDebridSkipAddNamesProblem reports why RealDebridSkipAddNames cannot be
// saved, or "" when it can.
func (d Debrid) RealDebridSkipAddNamesProblem() string {
	if len(d.RealDebridSkipAddNames) > RealDebridSkipAddNamesMax {
		return fmt.Sprintf("must have at most %d entries", RealDebridSkipAddNamesMax)
	}
	for _, entry := range d.RealDebridSkipAddNames {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return "entries must not be empty"
		}
		if utf8.RuneCountInString(entry) > RealDebridSkipAddNameMaxRune {
			return fmt.Sprintf("entries must be at most %d characters", RealDebridSkipAddNameMaxRune)
		}
	}
	return ""
}

// RealDebridSkippedAddName returns the RealDebridSkipAddNames entry that
// name contains, or "" when there is none. If an entry contains an
// uppercase letter, its text must match exactly. Otherwise, both strings
// are lowercased before matching. Blank entries never match.
func (d Debrid) RealDebridSkippedAddName(name string) string {
	if len(d.RealDebridSkipAddNames) == 0 || name == "" {
		return ""
	}
	lower := strings.ToLower(name)
	for _, entry := range d.RealDebridSkipAddNames {
		text := strings.TrimSpace(entry)
		if text == "" {
			continue
		}
		if strings.ContainsFunc(text, func(r rune) bool { return unicode.IsUpper(r) || unicode.IsTitle(r) }) {
			if strings.Contains(name, text) {
				return entry
			}
		} else if strings.Contains(lower, strings.ToLower(text)) {
			return entry
		}
	}
	return ""
}

// DebridProvider is one debrid account.
type DebridProvider struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"` // a config.DebridKinds value
	APIKey string `json:"apiKey"`
	// BaseURL overrides the service endpoint. Only kinds that run against
	// an operator-chosen endpoint (debridge) read it; other kinds ignore it.
	BaseURL  string `json:"baseUrl,omitempty"`
	Priority int    `json:"priority"` // lower is tried first
	Enabled  bool   `json:"enabled"`
	// ThroughputMbps overrides estimated account capacity (0 measures it).
	ThroughputMbps uint `json:"throughputMbps,omitempty"`
}

// DebridProviderProblem describes an invalid persisted account.
type DebridProviderProblem struct {
	Index   int
	Field   string
	Message string
}

// ProviderProblems is shared by the editor and provider construction. Indexes
// refer to the saved order, including disabled providers.
func (d Debrid) ProviderProblems() []DebridProviderProblem {
	var problems []DebridProviderProblem
	seen := make(map[string]bool)
	for i, p := range d.Providers {
		p = p.WithEffectiveBaseURL()
		add := func(field, message string) {
			problems = append(problems, DebridProviderProblem{i, fmt.Sprintf("debrid.providers[%d].%s", i, field), message})
		}
		if !slices.Contains(DebridKinds, p.Kind) {
			add("kind", "must be one of: "+strings.Join(DebridKinds, ", "))
		}
		if p.Kind == DebridDebridge && p.Enabled && strings.TrimSpace(p.BaseURL) == "" {
			add("baseUrl", "is required for this service")
		} else if p.BaseURL != "" {
			u, err := url.Parse(p.BaseURL)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				add("baseUrl", "must be an http(s) URL")
			}
		}
		if p.Enabled && strings.TrimSpace(p.APIKey) == "" {
			add("apiKey", "is required when the provider is enabled")
		}
		if p.ID != "" && seen[p.ID] {
			add("id", fmt.Sprintf("duplicate provider id %q", p.ID))
		}
		seen[p.ID] = true
	}
	return problems
}

// EnabledProviders reports whether any provider is enabled with a key.
func (d Debrid) EnabledProviders() bool {
	invalid := d.InvalidProviderIndexes()
	for i, p := range d.Providers {
		if p.Enabled && !invalid[i] && DebridKindAllowed(p.Kind) {
			return true
		}
	}
	return false
}

const (
	DebridDefaultURLsEnv       = "ETHER_DEBRID_DEFAULT_URLS"
	DebridDefaultURLsLockedEnv = "ETHER_DEBRID_DEFAULT_URLS_LOCKED"
)

type DebridDefaultURL struct {
	URL    string `json:"url"`
	Locked bool   `json:"locked,omitempty"`
}

func parseDebridDefaultURLs() (map[string]DebridDefaultURL, error) {
	locked := false
	if value := strings.TrimSpace(os.Getenv(DebridDefaultURLsLockedEnv)); value != "" {
		var err error
		locked, err = strconv.ParseBool(value)
		if err != nil {
			return nil, fmt.Errorf("%s must be a boolean", DebridDefaultURLsLockedEnv)
		}
	}
	entries := strings.TrimSpace(os.Getenv(DebridDefaultURLsEnv))
	if entries == "" {
		return nil, nil
	}
	defaults := make(map[string]DebridDefaultURL)
	for _, entry := range strings.Split(entries, ",") {
		kind, address, _ := strings.Cut(entry, "=")
		kind, address = strings.TrimSpace(kind), strings.TrimSpace(address)
		if kind != DebridDebridge {
			return nil, fmt.Errorf("%s contains a kind without a configurable address", DebridDefaultURLsEnv)
		}
		if _, exists := defaults[kind]; exists {
			return nil, fmt.Errorf("%s contains a duplicate kind", DebridDefaultURLsEnv)
		}
		base, err := ValidateMetadataBaseURL(address)
		if err != nil || base == "" {
			return nil, fmt.Errorf("%s requires HTTP(S) service addresses without credentials, queries or fragments", DebridDefaultURLsEnv)
		}
		defaults[kind] = DebridDefaultURL{URL: base, Locked: locked}
	}
	return defaults, nil
}

// EnvDebridDefaultURLs returns the process defaults, validated at startup.
func EnvDebridDefaultURLs() map[string]DebridDefaultURL {
	defaults, _ := parseDebridDefaultURLs()
	return defaults
}

// preserveLockedDebridAddresses keeps the stored owner address intact while the
// operator address is locked, so removing the lock can restore the prior route.
func preserveLockedDebridAddresses(next, prev []DebridProvider) error {
	defaults := EnvDebridDefaultURLs()
	for i, provider := range next {
		address := defaults[provider.Kind]
		if !address.Locked {
			continue
		}
		var saved string
		for j, old := range prev {
			if provider.ID == old.ID && provider.Kind == old.Kind && (provider.ID != "" || i == j) {
				saved = old.BaseURL
				break
			}
		}
		switch strings.TrimSpace(provider.BaseURL) {
		case "", address.URL, strings.TrimSpace(saved):
			next[i].BaseURL = saved
		default:
			return &OperatorLockError{Path: fmt.Sprintf("debrid.providers[%d].baseUrl", i)}
		}
	}
	return nil
}

// WithEffectiveBaseURL applies the operator's fallback or locked address.
func (p DebridProvider) WithEffectiveBaseURL() DebridProvider {
	if address, ok := EnvDebridDefaultURLs()[p.Kind]; ok && (address.Locked || strings.TrimSpace(p.BaseURL) == "") {
		p.BaseURL = address.URL
	}
	return p
}

// InvalidProviderIndexes marks saved accounts that must remain inert.
func (d Debrid) InvalidProviderIndexes() map[int]bool {
	invalid := make(map[int]bool)
	for _, problem := range d.ProviderProblems() {
		invalid[problem.Index] = true
	}
	return invalid
}
