package admin

import (
	"reflect"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestConsoleConfigSections(t *testing.T) {
	// Fixed inventory of putSection/getSection IDs in web/src: direct API
	// calls, ConfigSection endpoints, and ConnectedServices' SERVICES registry
	// (including its enable toggles and setup drawers). Forms without an
	// endpoint use putConfig and deliberately do not expand this allowlist.
	sections := []string{
		"availability", "cache", "catalog", "clientIdentity", "clients",
		"debrid", "indexerSites", "indexers", "livetv", "llm", "markers",
		"mdblist", "mediux", "napiprojekt", "napisy24", "opensubtitles", "outbound", "plex", "plexservers",
		"quality", "remuxdb", "resolver", "server", "simkl", "spike", "subdl",
		"subsource", "telemetry", "trakt", "transcode", "updates", "usenet",
	}
	for _, section := range sections {
		if field, ok := configSections[section]; !ok || field == "" {
			t.Errorf("console section %q is missing from configSections", section)
		}
	}
}

func TestConfigFieldAPIInventory(t *testing.T) {
	// These fields are saved through the dedicated Console workflows listed in
	// docs/settings-api-parity.md. The rest have generic section endpoints.
	dedicated := map[string]string{
		"arrIntegrations": "/arr-integrations/",
		"database":        "database setup and migration",
		"discMenus":       "/playback/disc-menus",
		"frontendPorts":   "/frontends/{id}/settings",
		"frontends":       "/frontends/{id}/settings",
		"pluginIndexers":  "/indexer-order",
		"plugins":         "/plugins and /config",
		"setupComplete":   "/setup/complete and /setup/reopen",
		"sharedCache":     "/config/cache",
		"signInProviders": "/viewers/sign-in-providers",
	}
	fields := make(map[string]bool)
	for f := range reflect.TypeFor[config.Config]().Fields() {
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		fields[name] = true
	}
	for _, name := range configSections {
		if !fields[name] {
			t.Errorf("section points to missing config field %q", name)
		}
	}
	for name := range dedicated {
		if !fields[name] {
			t.Errorf("dedicated route inventory points to missing config field %q", name)
		}
		delete(fields, name)
	}
	for _, name := range configSections {
		delete(fields, name)
	}
	for name := range fields {
		t.Errorf("config field %q is missing from the section and dedicated route inventories", name)
	}
}

func TestRemuxDBSectionValidation(t *testing.T) {
	cfg := config.Defaults(t.TempDir())
	for _, okURL := range []string{"", "https://remuxdb.1632022.xyz", "http://127.0.0.1:8080"} {
		cfg.RemuxDB.BaseURL = okURL
		if errs := ValidateConfigSections(cfg, []string{"remuxdb"}); len(errs) != 0 {
			t.Fatalf("ValidateConfigSections(%q) = %v, want none", okURL, errs)
		}
	}
	for _, badURL := range []string{"ftp://remux.example", "https://user:secret@remux.example"} {
		cfg.RemuxDB.BaseURL = badURL
		errs := ValidateConfigSections(cfg, []string{"remuxdb"})
		if len(errs) == 0 || errs[0].Field != "remuxdb.baseUrl" {
			t.Fatalf("ValidateConfigSections(%q) = %v, want remuxdb.baseUrl error", badURL, errs)
		}
	}
}

func TestTelemetrySectionValidation(t *testing.T) {
	cfg := config.Defaults(t.TempDir())
	for _, ok := range []string{"", "http://localhost:4318", "https://collector.example/otlp"} {
		cfg.Telemetry.Endpoint = ok
		if errs := ValidateConfigSections(cfg, []string{"telemetry"}); len(errs) != 0 {
			t.Fatalf("ValidateConfigSections(%q) = %v, want none", ok, errs)
		}
	}
	for _, bad := range []string{"collector:4318", "ftp://collector.example", "https://user:secret@collector.example"} {
		cfg.Telemetry.Endpoint = bad
		errs := ValidateConfigSections(cfg, []string{"telemetry"})
		if len(errs) == 0 || errs[0].Field != "telemetry.endpoint" {
			t.Fatalf("ValidateConfigSections(%q) = %v, want telemetry.endpoint error", bad, errs)
		}
	}
}
