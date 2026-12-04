package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

const ArrIntegrationsEnv = "ETHER_ARR_INTEGRATIONS"

// ArrIntegration supplies membership to one or more catalogue libraries.
type ArrIntegration struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	URL    string `json:"url"`
	APIKey string `json:"apiKey"`
}

func (a ArrIntegration) Brand() string {
	switch a.Kind {
	case "radarr":
		return "Radarr"
	case "sonarr":
		return "Sonarr"
	default:
		return ""
	}
}

func (a ArrIntegration) MediaType() string {
	if a.Kind == "sonarr" {
		return "show"
	}
	return "movie"
}

var arrID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,80}$`)

func (a *ArrIntegration) Normalize() error {
	if a.Brand() == "" || !arrID.MatchString(a.ID) {
		return errors.New("Choose Radarr or Sonarr and use a valid connection ID")
	}
	a.Name = strings.TrimSpace(a.Name)
	if a.Name == "" || len(a.Name) > 120 {
		return errors.New("Enter a connection name of up to 120 characters")
	}
	a.URL = strings.TrimRight(strings.TrimSpace(a.URL), "/")
	u, err := url.Parse(a.URL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(a.URL, "#") {
		return fmt.Errorf("Enter the HTTP or HTTPS address of your %s server", a.Brand())
	}
	a.APIKey = strings.TrimSpace(a.APIKey)
	if a.APIKey == "" || strings.IndexFunc(a.APIKey, func(c rune) bool { return c < 33 || c > 126 }) >= 0 || a.APIKey == "••••" {
		return fmt.Errorf("Enter a valid %s API key", a.Brand())
	}
	return nil
}

func (a ArrIntegration) ListURL() string {
	resource := "movie"
	if a.Kind == "sonarr" {
		resource = "series"
	}
	return a.URL + "/api/v3/" + resource
}

func normalizeArrIntegrations(rows []ArrIntegration) error {
	seen := make(map[string]bool, len(rows))
	for i := range rows {
		if err := rows[i].Normalize(); err != nil {
			return fmt.Errorf("arrIntegrations[%d]: %w", i, err)
		}
		id := rows[i].ID
		if seen[id] {
			return fmt.Errorf("arrIntegrations[%d]: connection IDs must be unique", i)
		}
		seen[id] = true
	}
	return nil
}
