package tvdb

import (
	"os"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

// BundledKey is set at build time via
// -ldflags "-X github.com/braedonsaunders/ether/internal/tvdb.BundledKey=...".
// Never commit a real key here. It makes TheTVDB available without a key of
// the owner's own; it is used only after the owner turns TheTVDB on, so a
// build that carries it never changes an existing server's metadata provider
// or episode order.
var BundledKey string

// APIKeyEnv supplies the TheTVDB key for this process, so container and
// service deployments can keep it out of config.json. When set it takes
// precedence over the key saved in the console and is never written to
// config.json. Unset it to go back to the saved key.
const APIKeyEnv = "ETHER_TVDB_API_KEY"

const DefaultAPIKeyEnv = "ETHER_TVDB_DEFAULT_API_KEY"

func EnvDefaultKey() string { return config.EnvMetadataDefaultKey(DefaultAPIKeyEnv) }

// Where the effective TheTVDB key comes from, as the console reports it.
const (
	KeySourceEnvironment = "environment"
	KeySourceOwner       = "owner"
	KeySourceBuiltIn     = "built-in"
	KeySourceNone        = "none"
)

// EnvKey returns the trimmed ETHER_TVDB_API_KEY value, or "".
func EnvKey() string { return strings.TrimSpace(os.Getenv(APIKeyEnv)) }

func bundledKey() string { return strings.TrimSpace(BundledKey) }

// HasBundledKey reports whether this build carries a TheTVDB key.
func HasBundledKey() bool { return bundledKey() != "" }

// ResolveKey returns the key TheTVDB requests use, or "" while it is off.
func ResolveKey(cfg config.Catalog) string {
	key, _ := ResolveCredential(cfg)
	return key
}

// ResolveCredential picks the environment key, the owner's saved key, the
// environment default, then the bundled key, and also reports whether the
// selected key belongs to the operator. The environment key always applies.
// Otherwise "TheTVDB off" disables every key, and the bundled key applies only
// once the owner has turned TheTVDB on with it (TVDBBuiltIn).
func ResolveCredential(cfg config.Catalog) (key string, operator bool) {
	if EnvKey() == "" && cfg.TVDBDisabled {
		return "", false
	}
	return credential(cfg, cfg.TVDBBuiltIn)
}

// CandidateCredential is the key TheTVDB would use once turned on, for
// testing a connection before the owner switches the source on.
func CandidateCredential(cfg config.Catalog) (key string, operator bool) {
	return credential(cfg, true)
}

func credential(cfg config.Catalog, builtIn bool) (string, bool) {
	if key := EnvKey(); key != "" {
		return key, true
	}
	if key := strings.TrimSpace(cfg.TVDBKey); key != "" {
		return key, false
	}
	if key := EnvDefaultKey(); key != "" {
		return key, true
	}
	if key := bundledKey(); builtIn && key != "" {
		return key, true
	}
	return "", false
}

// Enabled reports whether TheTVDB is on: the explicit setting, never the mere
// presence of a key this build carries.
func Enabled(cfg config.Catalog) bool { return ResolveKey(cfg) != "" }

// KeySource reports which key TheTVDB uses while it is on. "built-in" covers
// the environment default and the key this build carries, so the console can
// offer TheTVDB without asking for a key.
func KeySource(cfg config.Catalog) string {
	switch {
	case EnvKey() != "":
		return KeySourceEnvironment
	case strings.TrimSpace(cfg.TVDBKey) != "":
		return KeySourceOwner
	case EnvDefaultKey() != "" || bundledKey() != "":
		return KeySourceBuiltIn
	}
	return KeySourceNone
}
