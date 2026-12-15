package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

const PublishedAddressesEnv = "ETHER_PUBLISHED_ADDRESSES"
const PlexLANViewerEnv = "ETHER_PLEX_LAN_VIEWER_ID"
const PlexClaimEnv = "ETHER_PLEX_CLAIM"
const OwnerContactEnv = "ETHER_OWNER_CONTACT"

// UsenetServeArticlePrefixEnv fixes usenet.serveArticlePrefix (true or false).
const UsenetServeArticlePrefixEnv = "ETHER_USENET_SERVE_ARTICLE_PREFIX"

// RealDebridSkipAddNamesEnv fixes debrid.realDebridSkipAddNames (comma- or newline-separated entries).
const RealDebridSkipAddNamesEnv = "ETHER_REAL_DEBRID_SKIP_ADD_NAMES"

var integrationEnvironment = map[string]string{
	"trakt.clientId":         "ETHER_TRAKT_CLIENT_ID",
	"trakt.clientSecret":     "ETHER_TRAKT_CLIENT_SECRET",
	"simkl.clientId":         "ETHER_SIMKL_CLIENT_ID",
	"simkl.clientSecret":     "ETHER_SIMKL_CLIENT_SECRET",
	"openSubtitles.apiKey":   "ETHER_OPENSUBTITLES_API_KEY",
	"openSubtitles.username": "ETHER_OPENSUBTITLES_USERNAME",
	"openSubtitles.password": "ETHER_OPENSUBTITLES_PASSWORD",
	"subdl.apiKey":           "ETHER_SUBDL_API_KEY",
	"subsource.apiKey":       "ETHER_SUBSOURCE_API_KEY",
	"llm.apiKey":             "ETHER_LLM_API_KEY",
	"llm.speechApiKey":       "ETHER_LLM_SPEECH_API_KEY",
	"markers.apiKey":         "ETHER_INTRODB_API_KEY",
	"markers.skipDbApiKey":   "ETHER_SKIPDB_API_KEY",
	"prowlarr.url":           "ETHER_PROWLARR_URL",
	"prowlarr.apiKey":        "ETHER_PROWLARR_API_KEY",
}

// IntegrationEnvironmentSet reports whether a scalar integration field has an override.
func IntegrationEnvironmentSet(path string) bool {
	variable, ok := integrationEnvironment[path]
	return ok && strings.TrimSpace(os.Getenv(variable)) != ""
}

func integrationEnvironmentLocks() (map[string]settingLock, error) {
	locks := make(map[string]settingLock)
	if raw := strings.TrimSpace(os.Getenv("ETHER_SIGN_IN_PROVIDERS")); raw != "" {
		var providers []SignInProvider
		if err := json.Unmarshal([]byte(raw), &providers); err != nil {
			return nil, fmt.Errorf("ETHER_SIGN_IN_PROVIDERS: expected a list of providers")
		}
		if err := ValidateSignInProviders(providers); err != nil {
			return nil, fmt.Errorf("ETHER_SIGN_IN_PROVIDERS: %w", err)
		}
		lock, err := compileSettingLock("signInProviders", json.RawMessage(raw))
		if err != nil {
			return nil, err
		}
		lock.environment = "ETHER_SIGN_IN_PROVIDERS"
		locks[lock.path] = lock
	}
	if raw := strings.TrimSpace(os.Getenv(OwnerContactEnv)); raw != "" {
		lock, err := compileSettingLock("server.contact", json.RawMessage(raw))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", OwnerContactEnv, err)
		}
		lock.environment = OwnerContactEnv
		locks[lock.path] = lock
	}
	add := func(path, variable string, value any) error {
		raw, _ := json.Marshal(value)
		lock, err := compileSettingLock(path, raw)
		if err != nil {
			return fmt.Errorf("%s: %w", variable, err)
		}
		lock.environment = variable
		locks[path] = lock
		return nil
	}
	for path, variable := range map[string]string{"server.port": "ETHER_PORT", "server.consolePort": "ETHER_CONSOLE_PORT"} {
		raw := strings.TrimSpace(os.Getenv(variable))
		if raw == "" {
			continue
		}
		port, err := strconv.Atoi(raw)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("%s: want a port between 1 and 65535", variable)
		}
		if err := add(path, variable, port); err != nil {
			return nil, err
		}
	}
	for path, variable := range map[string]string{
		"updates.maintenanceStart": "ETHER_MAINTENANCE_START",
		"updates.maintenanceEnd":   "ETHER_MAINTENANCE_END",
	} {
		value := strings.TrimSpace(os.Getenv(variable))
		if value == "" {
			continue
		}
		if _, err := time.Parse("15:04", value); err != nil || len(value) != 5 {
			return nil, fmt.Errorf("%s: expected HH:MM", variable)
		}
		if err := add(path, variable, value); err != nil {
			return nil, err
		}
	}
	if raw := strings.TrimSpace(os.Getenv(PlexLANViewerEnv)); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id < 0 || id > 9007199254740991 {
			return nil, fmt.Errorf("%s: expected a viewer ID or 0 to disable", PlexLANViewerEnv)
		}
		if err := add("plex.lanViewerId", PlexLANViewerEnv, id); err != nil {
			return nil, err
		}
	}
	const mediaDelivery = "ETHER_MEDIA_DELIVERY"
	if mode := strings.ToLower(strings.TrimSpace(os.Getenv(mediaDelivery))); mode != "" {
		switch mode {
		case DeliveryRelay, DeliveryAuto, DeliveryRedirect:
		default:
			return nil, fmt.Errorf("%s: expected relay, auto, or redirect", mediaDelivery)
		}
		if err := add("server.mediaDelivery", mediaDelivery, mode); err != nil {
			return nil, err
		}
	}
	for _, setting := range []struct{ path, variable string }{
		{"transcode.seekPreviews", "ETHER_SEEK_PREVIEWS"},
		{"resolver.oneVersionPerResolution", "ETHER_ONE_VERSION_PER_RESOLUTION"},
		{"usenet.stagedHealth", "ETHER_USENET_STAGED_HEALTH"},
		{"plex.showUnwatchedEpisodeCounts", "ETHER_PLEX_SHOW_UNWATCHED_EPISODE_COUNTS"},
	} {
		raw := strings.ToLower(strings.TrimSpace(os.Getenv(setting.variable)))
		if raw == "" {
			continue
		}
		enabled, err := strconv.ParseBool(raw)
		switch raw {
		case "on":
			enabled, err = true, nil
		case "off":
			enabled, err = false, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s: expected true or false", setting.variable)
		}
		if err := add(setting.path, setting.variable, enabled); err != nil {
			return nil, err
		}
	}
	if raw := strings.ToLower(strings.TrimSpace(os.Getenv(UsenetServeArticlePrefixEnv))); raw != "" {
		on, err := strconv.ParseBool(raw)
		switch raw {
		case "on":
			on, err = true, nil
		case "off":
			on, err = false, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s: expected true or false", UsenetServeArticlePrefixEnv)
		}
		if err := add("usenet.serveArticlePrefix", UsenetServeArticlePrefixEnv, on); err != nil {
			return nil, err
		}
	}
	if raw := strings.TrimSpace(os.Getenv(RealDebridSkipAddNamesEnv)); raw != "" {
		var entries []string
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
			if entry := strings.TrimSpace(part); entry != "" {
				entries = append(entries, entry)
			}
		}
		if len(entries) == 0 {
			return nil, fmt.Errorf("%s: entries must not be empty", RealDebridSkipAddNamesEnv)
		}
		if err := add("debrid.realDebridSkipAddNames", RealDebridSkipAddNamesEnv, entries); err != nil {
			return nil, err
		}
	}
	for _, setting := range []struct{ path, variable string }{
		{"personalize.microReasons", "ETHER_PERSONALIZE_MICRO_REASONS"},
		{"personalize.sessionIntent", "ETHER_PERSONALIZE_SESSION_INTENT"},
	} {
		raw := strings.TrimSpace(os.Getenv(setting.variable))
		if raw == "" {
			continue
		}
		on, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: expected true or false", setting.variable)
		}
		if err := add(setting.path, setting.variable, on); err != nil {
			return nil, err
		}
	}
	const clockFormatEnv = "ETHER_PERSONALIZE_CLOCK_FORMAT"
	if raw, set := os.LookupEnv(clockFormatEnv); set {
		format := strings.TrimSpace(raw)
		switch format {
		case "", "12h", "24h":
		default:
			return nil, fmt.Errorf("%s: expected 12h, 24h, or an empty value to use the language", clockFormatEnv)
		}
		if err := add("personalize.clockFormat", clockFormatEnv, format); err != nil {
			return nil, err
		}
	}
	if raw := strings.ToLower(strings.TrimSpace(os.Getenv(TelemetryEnabledEnv))); raw != "" {
		on, err := strconv.ParseBool(raw)
		switch raw {
		case "on":
			on, err = true, nil
		case "off":
			on, err = false, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s: expected true or false", TelemetryEnabledEnv)
		}
		if err := add("telemetry.enabled", TelemetryEnabledEnv, on); err != nil {
			return nil, err
		}
	}
	if raw := strings.TrimSpace(os.Getenv(TelemetryEndpointEnv)); raw != "" {
		if !TelemetryEndpointValid(raw) {
			return nil, fmt.Errorf("%s: expected an http(s) URL without credentials", TelemetryEndpointEnv)
		}
		if err := add("telemetry.endpoint", TelemetryEndpointEnv, raw); err != nil {
			return nil, err
		}
	}
	for path, variable := range integrationEnvironment {
		value := strings.TrimSpace(os.Getenv(variable))
		if value == "" {
			continue
		}
		if path == "prowlarr.url" {
			if _, err := ProwlarrBaseURL(value); err != nil {
				return nil, fmt.Errorf("%s: %w", variable, err)
			}
		}
		if err := add(path, variable, value); err != nil {
			return nil, err
		}
	}
	for _, service := range []string{"trakt", "simkl"} {
		for _, key := range []string{"clientId", "clientSecret"} {
			if source, ok := locks[service+"."+key]; ok {
				if err := add(service+".enabled", source.environment, true); err != nil {
					return nil, err
				}
				break
			}
		}
	}

	for field, variable := range map[string]string{
		"webTheme":  "ETHER_JELLYFIN_WEB_THEME",
		"customCss": "ETHER_JELLYFIN_CUSTOM_CSS",
	} {
		if value, ok := os.LookupEnv(variable); ok {
			if err := add("frontends.jellyfin.settings."+field, variable, value); err != nil {
				return nil, err
			}
		}
	}

	raw := strings.TrimSpace(os.Getenv(PublishedAddressesEnv))
	if raw == "" {
		return locks, nil
	}
	for i, entry := range strings.Split(raw, ",") {
		id, address, _ := strings.Cut(entry, "=")
		id = strings.TrimSpace(id)
		switch id {
		case "jellyfin", "emby", "silo", "vela", "stremio", "webdav", "m3u", "xtream":
		default:
			return nil, fmt.Errorf("%s: entry %d needs a supported app ID", PublishedAddressesEnv, i+1)
		}
		path := "frontends." + id + ".publishedAddresses"
		if _, exists := locks[path]; exists {
			return nil, fmt.Errorf("%s: duplicate entry for %s", PublishedAddressesEnv, id)
		}
		normalized, err := clientnet.ParsePublishedURL(address)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid address for %s", PublishedAddressesEnv, id)
		}
		locks[path] = settingLock{
			path: path, environment: PublishedAddressesEnv, value: []string{normalized},
			get: func(c Config) any { return c.Frontends[id].PublishedAddresses },
			set: func(c *Config, value any) {
				if c.Frontends == nil {
					c.Frontends = map[string]Frontend{"plex": {Enabled: true}}
				}
				fe := c.Frontends[id]
				fe.PublishedAddresses = value.([]string)
				c.Frontends[id] = fe
			},
		}
	}
	return locks, nil
}

// EnvironmentLock names the variable responsible for a setting, when present.
func (s *Store) EnvironmentLock(path string) string {
	for _, lock := range s.settingLocks {
		if lock.path == path {
			return lock.environment
		}
	}
	return ""
}

// EnvironmentLocks reports the source variable for each active config lock.
func (s *Store) EnvironmentLocks() map[string]string {
	paths := make(map[string]string)
	for _, lock := range s.settingLocks {
		if lock.environment != "" {
			paths[lock.path] = lock.environment
		}
	}
	return paths
}

// EnvPlexClaimSet reports whether startup has a claim code.
func EnvPlexClaimSet() bool {
	return strings.TrimSpace(os.Getenv(PlexClaimEnv)) != ""
}
