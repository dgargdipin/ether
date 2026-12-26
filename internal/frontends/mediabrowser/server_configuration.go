package mediabrowser

import (
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// serverConfiguration projects Ether settings onto the MediaBrowser wire
// contract. Keep it explicit so credentials and internal paths stay private.
func (i *instance) serverConfiguration(w http.ResponseWriter, r *http.Request) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	// Jellyfin allows authenticated reads. Emby requires an administrator.
	if i.protocol == "emby" && (!viewer.IsOwner || viewer.Delegated) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	cfg := frontend.HostConfig{}
	if i.host.HostConfig != nil {
		cfg = i.host.HostConfig()
	}
	name := i.info.ServerName
	if i.host.Config != nil {
		name = frontend.AdvertisedName(i.host.Config())
	}
	language, _, _ := strings.Cut(cfg.Catalog.Language, "-")
	if language == "" {
		language = "en"
	}
	region := strings.ToUpper(cfg.Catalog.Region)
	if region == "" {
		region = "US"
	}
	jsonReply(w, map[string]any{
		"ServerName":                   name,
		"IsStartupWizardCompleted":     i.host.Identity.SetupComplete(),
		"PreferredMetadataLanguage":    language,
		"MetadataCountryCode":          region,
		"UICulture":                    "en-US",
		"QuickConnectAvailable":        i.quickEnabled(),
		"EnableLegacyAuthorization":    true,
		"EnableFolderView":             true,
		"DisplaySpecialsWithinSeasons": true,
		"MinResumePct":                 5,
		"MaxResumePct":                 90,
		"SortReplaceCharacters":        []string{".", "+", "%"},
		"SortRemoveCharacters":         []string{",", "&", "-", "{", "}", "'"},
		"SortRemoveWords":              []string{"the", "a", "an"},
		"MetadataOptions":              []any{},
		"ContentTypes":                 []any{},
		"PathSubstitutions":            []any{},
		"CodecsUsed":                   []string{},
		"PluginRepositories":           []any{},
	})
}
