// Package fanart implements an image-only Fanart.tv API client.
package fanart

import (
	"os"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

// DefaultBaseURL is the default Fanart.tv API base URL.
const DefaultBaseURL = "https://webservice.fanart.tv/v3.2"

// BaseURLEnv overrides the Fanart.tv API base URL for this process.
const BaseURLEnv = config.FanartBaseURLEnv

// APIKeyEnv supplies the Fanart.tv project API key for this process without writing it
// to config.json.
const APIKeyEnv = "ETHER_FANART_API_KEY"

// Where the effective Fanart.tv key comes from, as the console reports it.
const (
	KeySourceEnvironment = "environment"
	KeySourceOwner       = "owner"
	KeySourceNone        = "none"
)

// EffectiveBaseURL returns the validated ETHER_FANART_BASE_URL override, or
// DefaultBaseURL when unset or invalid.
func EffectiveBaseURL() string {
	return config.EffectiveMetadataBaseURL(BaseURLEnv, DefaultBaseURL)
}

// EnvKey returns the trimmed ETHER_FANART_API_KEY value, or "".
func EnvKey() string { return strings.TrimSpace(os.Getenv(APIKeyEnv)) }

// ResolveCredential returns the active Fanart.tv API key and whether it belongs
// to the operator environment. When ETHER_FANART_API_KEY is unset,
// FanartDisabled turns the integration off.
func ResolveCredential(cfg config.Catalog) (key string, operator bool) {
	if env := EnvKey(); env != "" {
		return env, true
	}
	if cfg.FanartDisabled {
		return "", false
	}
	if owner := strings.TrimSpace(cfg.FanartKey); owner != "" {
		return owner, false
	}
	return "", false
}

// CandidateCredential returns the key Fanart.tv would use if enabled, for
// testing connections before switching the source on.
func CandidateCredential(cfg config.Catalog) (key string, operator bool) {
	if env := EnvKey(); env != "" {
		return env, true
	}
	if owner := strings.TrimSpace(cfg.FanartKey); owner != "" {
		return owner, false
	}
	return "", false
}

// KeySource reports the source of the Fanart.tv key.
func KeySource(cfg config.Catalog) string {
	switch {
	case EnvKey() != "":
		return KeySourceEnvironment
	case strings.TrimSpace(cfg.FanartKey) != "":
		return KeySourceOwner
	default:
		return KeySourceNone
	}
}

// Enabled reports whether Fanart.tv has an active credential.
func Enabled(cfg config.Catalog) bool {
	key, _ := ResolveCredential(cfg)
	return key != ""
}
