package config

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const ArrIntegrationsEnv = "ETHER_ARR_INTEGRATIONS"

// ArrIntegration supplies membership to one or more catalogue libraries.
type ArrIntegration struct {
	ArrSyncSettings
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	APIKey   string `json:"apiKey"`
	Disabled bool   `json:"disabled,omitempty"`
	Mode     string `json:"mode,omitempty"`

	HandleDownloads *bool             `json:"handleDownloads,omitempty"`
	DownloadClient  ArrDownloadClient `json:"downloadClient,omitzero"`
}

// ArrSyncSettings are the live sync, local playback and add defaults for a connection.
type ArrSyncSettings struct {
	WebhookBaseURL   string         `json:"webhookBaseUrl,omitempty"`
	ArrPath          string         `json:"arrPath,omitempty"`
	EtherPath        string         `json:"etherPath,omitempty"`
	ArrMountPath     string         `json:"arrMountPath,omitempty"`
	EtherMountPath   string         `json:"etherMountPath,omitempty"`
	MountPairs       []ArrMountPair `json:"mountPairs,omitempty"`
	RootFolder       string         `json:"rootFolder,omitempty"`
	QualityProfileID int            `json:"qualityProfileId,omitempty"`
	TagIDs           []int          `json:"tagIds,omitempty"`
	Monitor          string         `json:"monitor,omitempty"`
	SeasonFolder     bool           `json:"seasonFolder,omitempty"`
}

// ArrMountPair maps an Arr link target to a folder on the Ether host.
type ArrMountPair struct {
	ArrPath   string `json:"arrPath"`
	EtherPath string `json:"etherPath"`
}

func (a *ArrSyncSettings) normalizeTagIDs() {
	if len(a.TagIDs) == 0 {
		a.TagIDs = nil
	}
}

func (a *ArrSyncSettings) normalize() error {
	a.normalizeTagIDs()
	a.WebhookBaseURL = strings.TrimRight(strings.TrimSpace(a.WebhookBaseURL), "/")
	if a.WebhookBaseURL != "" {
		u, err := url.Parse(a.WebhookBaseURL)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
			u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(a.WebhookBaseURL, "#") {
			return errors.New("Enter an HTTP or HTTPS Ether address for live updates")
		}
	}
	if (a.ArrPath == "") != (a.EtherPath == "") || (a.EtherPath != "" && !filepath.IsAbs(a.EtherPath)) {
		return errors.New("Enter both path mapping folders and use an absolute Ether path")
	}
	var mounts []ArrMountPair
	// Read the legacy pair first. After normalization, only persist the list.
	for _, pair := range append([]ArrMountPair{{ArrPath: a.ArrMountPath, EtherPath: a.EtherMountPath}}, a.MountPairs...) {
		pair.ArrPath = strings.TrimSpace(pair.ArrPath)
		pair.EtherPath = strings.TrimSpace(pair.EtherPath)
		if pair.ArrPath == "" && pair.EtherPath == "" {
			continue
		}
		if pair.ArrPath == "" || !filepath.IsAbs(pair.EtherPath) {
			return errors.New("Enter both mount mapping folders, with an absolute Ether mount path")
		}
		mounts = append(mounts, pair)
	}
	a.MountPairs = mounts
	a.ArrMountPath, a.EtherMountPath = "", ""
	if a.Monitor != "" && !slices.Contains([]string{"all", "future", "missing", "existing", "firstSeason", "latestSeason", "none"}, a.Monitor) {
		return errors.New("Choose a supported Sonarr monitoring option")
	}
	return nil
}

// ArrDownloadClient configures the import folder and how Servarr reaches Ether.
type ArrDownloadClient struct {
	EtherURL      string `json:"etherUrl"`
	CompletedPath string `json:"completedPath"`
	RemotePath    string `json:"remotePath,omitempty"`
}

func (a ArrIntegration) HandlesDownloads() bool {
	return a.Mode == "full" && (a.HandleDownloads == nil || *a.HandleDownloads)
}

func (d *ArrDownloadClient) normalize(enabled bool) error {
	d.EtherURL = strings.TrimRight(strings.TrimSpace(d.EtherURL), "/")
	d.CompletedPath = strings.TrimSpace(d.CompletedPath)
	d.RemotePath = strings.TrimSpace(d.RemotePath)
	if !enabled {
		return nil
	}
	u, err := url.Parse(d.EtherURL)
	if d.EtherURL != "" && (err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(d.EtherURL, "#")) {
		return errors.New("Enter the HTTP or HTTPS address the download client uses to reach Ether")
	}
	if d.CompletedPath != "" && (!filepath.IsAbs(d.CompletedPath) || filepath.Dir(filepath.Clean(d.CompletedPath)) == filepath.Clean(d.CompletedPath)) {
		return errors.New("Use an absolute, dedicated completed folder for Ether")
	}
	return nil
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
	if a.Mode == "" {
		a.Mode = "readonly"
	}
	if a.Mode != "readonly" && a.Mode != "full" {
		return errors.New("Choose Read only or Full integration")
	}
	if err := a.ArrSyncSettings.normalize(); err != nil {
		return err
	}
	return a.DownloadClient.normalize(a.HandlesDownloads())
}

func (a ArrIntegration) Resource() string {
	resource := "movie"
	if a.Kind == "sonarr" {
		resource = "series"
	}
	return resource
}

func (a ArrIntegration) ListURL() string {
	return a.URL + "/api/v3/" + a.Resource()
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
