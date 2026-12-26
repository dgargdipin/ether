package config

import (
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Metadata endpoint environment overrides let operators route Ether's metadata
// HTTP traffic through an internal caching proxy or mirror without editing
// config.json. Values are validated as http:// or https:// base URLs with no
// credentials, query string, or fragment; invalid values are ignored with a
// startup warning.
const (
	TMDBBaseURLEnv    = "ETHER_TMDB_BASE_URL"
	TVDBBaseURLEnv    = "ETHER_TVDB_BASE_URL"
	FanartBaseURLEnv  = "ETHER_FANART_BASE_URL"
	MDBListBaseURLEnv = "ETHER_MDBLIST_BASE_URL"
	CinemetaURLEnv    = "ETHER_CINEMETA_URL"
)

// MetadataEndpointOverride describes one active environment base URL override
// as reported to the console.
type MetadataEndpointOverride struct {
	Variable string `json:"variable"`
	URL      string `json:"url"`
}

// InvalidMetadataEndpoint describes an invalid metadata base URL environment
// variable value ignored at startup. Err never contains the raw value.
type InvalidMetadataEndpoint struct {
	Variable string
	Err      error
}

type metadataEndpointSpec struct {
	service  string
	variable string
}

var metadataEndpointSpecs = []metadataEndpointSpec{
	{service: "tmdb", variable: TMDBBaseURLEnv},
	{service: "tvdb", variable: TVDBBaseURLEnv},
	{service: "fanart", variable: FanartBaseURLEnv},
	{service: "mdblist", variable: MDBListBaseURLEnv},
	{service: "cinemeta", variable: CinemetaURLEnv},
}

// ValidateMetadataBaseURL validates and normalizes a metadata API base URL.
// Blank input returns ("", nil). Returned errors never include the raw value.
func ValidateMetadataBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if strings.IndexFunc(raw, func(r rune) bool { return r <= 0x20 || r == 0x7f }) >= 0 {
		return "", errors.New("must not contain spaces or control characters")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" {
		return "", errors.New("must be a valid http:// or https:// URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("scheme must be http or https")
	}
	if u.User != nil {
		return "", errors.New("must not contain credentials")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("must not contain a query string or fragment")
	}
	host := u.Hostname()
	if host == "" || strings.Contains(host, "\\") {
		return "", errors.New("host is required")
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", errors.New("port must be between 1 and 65535")
	}
	if port := u.Port(); port != "" {
		n, perr := strconv.Atoi(port)
		if perr != nil || n < 1 || n > 65535 {
			return "", errors.New("port must be between 1 and 65535")
		}
	} else if strings.Contains(u.Host, ":") && !strings.HasPrefix(u.Host, "[") {
		if _, _, serr := net.SplitHostPort(u.Host); serr != nil {
			return "", errors.New("host and port are not valid")
		}
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u.String(), nil
}

// EnvMetadataBaseURL reads and validates envVar. An unset or blank variable
// returns ("", nil). An invalid value returns ("", err).
func EnvMetadataBaseURL(envVar string) (string, error) {
	return ValidateMetadataBaseURL(os.Getenv(envVar))
}

// EffectiveMetadataBaseURL returns the validated environment base URL override
// for envVar, or fallback (without a trailing slash) when unset or invalid.
func EffectiveMetadataBaseURL(envVar, fallback string) string {
	if override, err := EnvMetadataBaseURL(envVar); err == nil && override != "" {
		return override
	}
	return strings.TrimRight(fallback, "/")
}

// EnvMetadataEndpoints returns all active, valid metadata endpoint overrides
// keyed by service id ("tmdb", "tvdb", "mdblist", "cinemeta"). Returns nil
// when none are set.
func EnvMetadataEndpoints() map[string]MetadataEndpointOverride {
	var out map[string]MetadataEndpointOverride
	for _, spec := range metadataEndpointSpecs {
		u, err := EnvMetadataBaseURL(spec.variable)
		if err != nil || u == "" {
			continue
		}
		if out == nil {
			out = make(map[string]MetadataEndpointOverride)
		}
		out[spec.service] = MetadataEndpointOverride{
			Variable: spec.variable,
			URL:      u,
		}
	}
	return out
}

// InvalidEnvMetadataEndpoints reports every metadata base URL environment
// variable that is set to a non-empty invalid value.
func InvalidEnvMetadataEndpoints() []InvalidMetadataEndpoint {
	var invalid []InvalidMetadataEndpoint
	for _, spec := range metadataEndpointSpecs {
		if _, err := EnvMetadataBaseURL(spec.variable); err != nil {
			invalid = append(invalid, InvalidMetadataEndpoint{
				Variable: spec.variable,
				Err:      err,
			})
		}
	}
	return invalid
}
