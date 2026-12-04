package tvdb

import (
	"os"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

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

// ResolveKey returns the environment key, then the saved key, then the environment default.
func ResolveKey(saved string) string {
	key, _ := ResolveCredential(saved)
	return key
}

// ResolveCredential also reports whether the selected key belongs to the operator.
func ResolveCredential(saved string) (key string, operator bool) {
	if key := EnvKey(); key != "" {
		return key, true
	}
	if key := strings.TrimSpace(saved); key != "" {
		return key, false
	}
	key = EnvDefaultKey()
	return key, key != ""
}

// KeySource reports which key ResolveKey uses.
func KeySource(saved string) string {
	switch {
	case EnvKey() != "":
		return KeySourceEnvironment
	case strings.TrimSpace(saved) != "":
		return KeySourceOwner
	case EnvDefaultKey() != "":
		return KeySourceBuiltIn
	}
	return KeySourceNone
}
