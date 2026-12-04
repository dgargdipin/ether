package config

import (
	"net/url"
	"os"
	"strings"
)

const ReleaseBlocklistURLsEnv = "ETHER_RELEASE_BLOCKLIST_URLS"
const ReleaseHealthHubURLEnv = "ETHER_RELEASE_HEALTH_HUB_URL"
const ReleaseHealthDefaultsEnv = "ETHER_RELEASE_HEALTH_DEFAULTS"
const MaxReleaseBlocklistURLs = 8

// ReleaseHealth configures optional sharing and subscriptions for Usenet releases.
type ReleaseHealth struct {
	BlocklistURLs []string `json:"blocklistUrls,omitempty"`
	HubURL        string   `json:"hubUrl,omitempty"`
	Lookup        *bool    `json:"lookup,omitempty"`
	Report        *bool    `json:"report,omitempty"`
	PlayEvents    *bool    `json:"playEvents,omitempty"`
}

// ReleaseHealthDefaults contains the effective sharing switches.
type ReleaseHealthDefaults struct {
	Lookup     bool `json:"lookup"`
	Report     bool `json:"report"`
	PlayEvents bool `json:"playEvents"`
}

type EffectiveReleaseHealth struct {
	BlocklistURLs []string
	HubURL        string
	ReleaseHealthDefaults
}

// OperatorReleaseHealthDefaults returns nil when the operator has not set defaults.
func OperatorReleaseHealthDefaults() *ReleaseHealthDefaults {
	raw, set := os.LookupEnv(ReleaseHealthDefaultsEnv)
	if !set {
		return nil
	}
	var defaults ReleaseHealthDefaults
	for _, entry := range strings.Split(raw, ",") {
		switch strings.TrimSpace(entry) {
		case "lookup":
			defaults.Lookup = true
		case "report":
			defaults.Report = true
		case "playEvents":
			defaults.PlayEvents = true
		}
	}
	return &defaults
}

func EnvReleaseBlocklistURLs() (string, bool) { return os.LookupEnv(ReleaseBlocklistURLsEnv) }
func EnvReleaseHealthHubURL() (string, bool)  { return os.LookupEnv(ReleaseHealthHubURLEnv) }

func ReleaseHealthURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 4096 && u.Hostname() != "" &&
		(u.Scheme == "https" || u.Scheme == "http") && u.User == nil && u.Fragment == ""
}

// OperatorReleaseBlocklistURLs returns the deployment's read-only feeds.
func OperatorReleaseBlocklistURLs() []string {
	raw, _ := EnvReleaseBlocklistURLs()
	return mergeReleaseBlocklistURLs(strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' }), nil)
}

func mergeReleaseBlocklistURLs(first, second []string) []string {
	var urls []string
	seen := make(map[string]bool)
	for _, group := range [][]string{first, second} {
		for _, raw := range group {
			if len(urls) == MaxReleaseBlocklistURLs {
				return urls
			}
			if u := strings.TrimSpace(raw); ReleaseHealthURL(u) && !seen[u] {
				urls = append(urls, u)
				seen[u] = true
			}
		}
	}
	return urls
}

func (c ReleaseHealth) Effective() EffectiveReleaseHealth {
	effective := EffectiveReleaseHealth{
		BlocklistURLs: mergeReleaseBlocklistURLs(OperatorReleaseBlocklistURLs(), c.BlocklistURLs),
		HubURL:        c.HubURL,
	}
	if raw, set := EnvReleaseHealthHubURL(); set {
		effective.HubURL = strings.TrimSpace(raw)
	}
	if defaults := OperatorReleaseHealthDefaults(); defaults != nil {
		effective.ReleaseHealthDefaults = *defaults
	}
	if c.Lookup != nil {
		effective.Lookup = *c.Lookup
	}
	if c.Report != nil {
		effective.Report = *c.Report
	}
	if c.PlayEvents != nil {
		effective.PlayEvents = *c.PlayEvents
	}
	return effective
}

// UsenetReleaseHealth reads from the immutable configuration snapshot.
func (s *Store) UsenetReleaseHealth() (EffectiveReleaseHealth, []UsenetProvider) {
	u := s.Read().Usenet
	return u.ReleaseHealth.Effective(), u.Providers
}
