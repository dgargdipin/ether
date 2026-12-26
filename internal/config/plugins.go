package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"path"
	"strings"
)

// OfficialCatalogueURL is the Ether plugin marketplace: the signed index
// built from https://github.com/braedonsaunders/ether-plugins, where plugin
// authors submit entries by pull request.
const OfficialCatalogueURL = "https://braedonsaunders.github.io/ether-plugins/index.json"

// OfficialCataloguePublicKey verifies OfficialCatalogueURL's index.json.sig.
const OfficialCataloguePublicKey = "vy26IJ+BfNVKqj9jHhrSszio24Jab76fC2L33cfBEm8="

// Plugins configures the signed plugin catalogue (SPEC WS12). With no
// IndexURL Ether reads the official marketplace; an owner who runs their
// own catalogue sets both IndexURL and the PublicKey that signs it.
type Plugins struct {
	Marketplaces     []Marketplace                  `json:"marketplaces,omitzero"`
	ShowAdultContent bool                           `json:"showAdultContent,omitempty"`
	RuntimeLimits    PluginRuntimeLimits            `json:"runtimeLimits,omitempty"`
	RuntimeOverrides map[string]PluginRuntimeLimits `json:"runtimeOverrides,omitempty"`
	// IndexURL is the URL of index.json (with a sibling index.json.sig).
	// Empty means the official marketplace.
	IndexURL string `json:"indexUrl,omitempty"`
	// PublicKey is the base64-encoded ed25519 public key that signs index.json.
	PublicKey string `json:"publicKey,omitempty"`
}

// Catalogue returns the index URL and the key that must sign it: the
// owner's own catalogue when IndexURL is set, else the official marketplace.
// An owner URL is never paired with the official key.
func (p Plugins) Catalogue() (indexURL, publicKey string) {
	if url := strings.TrimSpace(p.IndexURL); url != "" {
		return url, strings.TrimSpace(p.PublicKey)
	}
	return OfficialCatalogueURL, OfficialCataloguePublicKey
}

// Marketplace is an index and the key trusted to sign it.
type Marketplace struct {
	IndexURL  string `json:"indexUrl"`
	PublicKey string `json:"publicKey"`
}

func OfficialMarketplace() Marketplace {
	return Marketplace{IndexURL: OfficialCatalogueURL, PublicKey: OfficialCataloguePublicKey}
}

func (p Plugins) MarketplaceList() []Marketplace {
	if p.Marketplaces != nil {
		return p.Marketplaces
	}
	indexURL, key := p.Catalogue()
	return []Marketplace{{IndexURL: indexURL, PublicKey: key}}
}

// ParseMarketplace accepts a link with a key fragment or a URL and key.
func ParseMarketplace(link, key string) (Marketplace, error) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") ||
		u.User != nil || path.Base(u.Path) != "index.json" {
		return Marketplace{}, errors.New("Enter a marketplace link that ends in index.json.")
	}
	key = strings.TrimSpace(key)
	if u.Fragment != "" {
		fragmentKey, ok := strings.CutPrefix(u.Fragment, "key=")
		if !ok || key != "" {
			return Marketplace{}, errors.New("Enter the signing key in the link or in the signing key field.")
		}
		key = fragmentKey
		u.Fragment, u.RawFragment = "", ""
	}
	indexURL := u.String()
	officialURL := indexURL == OfficialCatalogueURL
	if officialURL && key == "" {
		return OfficialMarketplace(), nil
	}
	canonical, err := MarketplacePublicKey(key)
	if err != nil {
		return Marketplace{}, err
	}
	if officialURL != (canonical == OfficialCataloguePublicKey) {
		return Marketplace{}, errors.New("The official signing key only works with the official marketplace.")
	}
	return Marketplace{IndexURL: indexURL, PublicKey: canonical}, nil
}

func MarketplacePublicKey(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if b, err := hex.DecodeString(raw); err == nil && len(b) == ed25519.PublicKeySize {
		return base64.StdEncoding.EncodeToString(b), nil
	}
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := encoding.DecodeString(raw); err == nil && len(b) == ed25519.PublicKeySize {
			return base64.StdEncoding.EncodeToString(b), nil
		}
	}
	return "", errors.New("Enter a valid marketplace signing key.")
}

func NormalizeMarketplaces(list []Marketplace) ([]Marketplace, error) {
	out := make([]Marketplace, 0, len(list))
	seen := make(map[string]bool, len(list))
	for _, entry := range list {
		market, err := ParseMarketplace(entry.IndexURL, entry.PublicKey)
		if err != nil {
			return nil, err
		}
		if seen[market.IndexURL] {
			return nil, errors.New("This marketplace is already in the list.")
		}
		seen[market.IndexURL] = true
		out = append(out, market)
	}
	return out, nil
}

// PluginRuntimeLimits are owner-controlled ceilings, not allocations. Zero
// inherits the default (globally) or the global ceiling (per plugin).
type PluginRuntimeLimits struct {
	// UploadBytes is the per-plugin staged request ceiling. Zero uses 64 MiB.
	UploadBytes int64 `json:"uploadBytes,omitempty"`
	// DurableBytes and DurableFiles override the per-plugin saved blob quota.
	DurableBytes int64 `json:"durableBytes,omitempty"`
	DurableFiles int   `json:"durableFiles,omitempty"`
	// DurableFreePercent sets the global free-space share for raised quotas. Zero uses 25%.
	DurableFreePercent   int   `json:"durableFreePercent,omitempty"`
	FetchBytes           int64 `json:"fetchBytes,omitempty"`
	ArchiveMemberBytes   int64 `json:"archiveMemberBytes,omitempty"`
	ArchiveExpandedBytes int64 `json:"archiveExpandedBytes,omitempty"`
	ArchiveMembers       int   `json:"archiveMembers,omitempty"`
	MaxItems             int   `json:"maxItems,omitempty"`
	// ListItems is how many titles one sync of each plugin list reads.
	// Globally it caps what lists ask for; per plugin it replaces it.
	ListItems   int    `json:"listItems,omitempty"`
	MemoryBytes uint64 `json:"memoryBytes,omitempty"`
	Deadline    string `json:"deadline,omitempty"`
	UnitBudget  int64  `json:"unitBudget,omitempty"` // zero means effectively unlimited
	PoolSize    int    `json:"poolSize,omitempty"`   // hosted instance pool ceiling; default 4, max 16
}
