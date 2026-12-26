package newznab

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/langtag"
)

// FeedGenerationUpgrade matches the previous and current result identities
// for a configured source, including disabled sources.
type FeedGenerationUpgrade struct {
	SourceID string
	Previous string
	Current  string
}

func FeedGenerationUpgrades(indexers []config.Indexer) []FeedGenerationUpgrade {
	upgrades := make([]FeedGenerationUpgrade, 0, len(indexers))
	for _, cfg := range indexers {
		// Only enabled sources wrote evidence. A Prowlarr tag stop sets
		// its own flag without changing the last synced source settings.
		cfg.Enabled = true
		cfg.ProwlarrTagStopped = false
		u := FeedGenerationUpgrade{
			SourceID: indexerIDFor(cfg),
			Previous: legacyFeedGeneration(cfg),
			Current:  feedGeneration(cfg),
		}
		upgrades = append(upgrades, u)
		if cfg.ProwlarrImport != nil && !cfg.ProwlarrImport.Enabled {
			// A sync can turn the source off in both the saved row and
			// the import baseline. Try the earlier enabled spelling as
			// well, keeping its endpoint and categories exact.
			imported := *cfg.ProwlarrImport
			imported.Enabled = true
			cfg.ProwlarrImport = &imported
			u.Previous = legacyFeedGeneration(cfg)
			upgrades = append(upgrades, u)
		}
		// Also preserve rows written by the first result-fingerprint build.
		if previous := resultFingerprint(cfg, true); previous != u.Current {
			u.Previous = previous
			upgrades = append(upgrades, u)
		}
	}
	return upgrades
}

// legacyFeedGeneration reproduces the exact input used in stored feed evidence
// and gate policies before result fingerprints were introduced.
func legacyFeedGeneration(cfg config.Indexer) string {
	raw, _ := json.Marshal(cfg)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func feedGeneration(cfg config.Indexer) string {
	return resultFingerprint(cfg, false)
}

func resultFingerprint(cfg config.Indexer, firstVersion bool) string {
	kind := cfg.Kind
	if kind == "" {
		kind = config.IndexerKindNewznab
	}
	protocol := cfg.Protocol
	switch {
	case cfg.IsTorrent():
		protocol = "torrent"
	case protocol == "" && (firstVersion || !cfg.IsBuiltin()):
		protocol = "usenet"
	}
	identity := struct {
		Endpoint, Kind, Protocol, Language string
		Anime                              bool
		OwnLibrary                         bool `json:",omitempty"`
		Movies, TV                         []int
		Definition, Plugin                 string
		Settings                           map[string]string `json:",omitempty"`
	}{
		Endpoint: feedEndpoint(cfg, firstVersion), Kind: kind, Protocol: protocol,
		Language: langtag.CanonicalBCP47(cfg.Language), Anime: namedAnimeSource(cfg),
	}
	if hasRecentFeed(cfg) {
		movies, tv := cfg.MovieCategories, cfg.TVCategories
		if firstVersion {
			movies, tv = recentMovieAndTVCategories(cfg)
		}
		identity.Movies = sortedFeedCategories(movies)
		identity.TV = sortedFeedCategories(tv)
	}
	switch kind {
	case config.IndexerKindCardigann:
		// Definitions can use settings for query filters, sorting and parsing.
		identity.Definition, identity.Settings = cfg.Definition, cfg.Settings
	case config.IndexerKindAddon:
		identity.Plugin = cfg.Plugin
		identity.OwnLibrary = cfg.OwnLibrary && !firstVersion
	}
	raw, _ := json.Marshal(identity)
	sum := sha256.Sum256(raw)
	return "results-v1:" + hex.EncodeToString(sum[:])
}

func sortedFeedCategories(categories []int) []int {
	if len(categories) == 0 {
		return nil
	}
	out := slices.Clone(categories)
	slices.Sort(out)
	return slices.Compact(out)
}

func feedEndpoint(cfg config.Indexer, firstVersion bool) string {
	raw := strings.TrimSpace(cfg.URL)
	if cfg.IsStremio() && !firstVersion {
		if base, err := config.StremioBaseURL(raw); err == nil {
			base.ForceQuery = false
			base.RawFragment = ""
			raw = base.String()
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	path := strings.TrimRight(u.EscapedPath(), "/")
	if cfg.IsZilean() {
		path = zileanTorznabBase(path)
	}
	u.RawPath = path
	u.Path, _ = url.PathUnescape(path)
	if !cfg.UsesBackend() {
		u.User = nil
		q := u.Query()
		for k := range q {
			if strings.EqualFold(k, "apikey") {
				delete(q, k)
			}
		}
		u.RawQuery = q.Encode()
		u.ForceQuery = false
		u.Fragment, u.RawFragment = "", ""
	}
	return u.String()
}
