package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// A saved list must reload exactly: decoding a file's array over the
// default slice must not let an element inherit default fields the file
// omits (omitempty zero values).
func TestOpenDoesNotLeakDefaultSliceElements(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update(func(c *Config) error {
		c.Quality.MigratedRules = 1
		c.Quality.Rules = []QualityRule{{ID: "r_ios12345", Devices: []DeviceMatch{{Contains: "iOS"}}, Profile: "720p"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rules := s2.Get().Quality.Rules
	want := QualityRule{ID: "r_ios12345", Devices: []DeviceMatch{{Contains: "iOS"}}, Profile: "720p"}
	if len(rules) != 1 || !reflect.DeepEqual(rules[0], want) {
		t.Fatalf("reloaded rules = %+v, want only the iOS rule", rules)
	}
}

// Sections and keys the file lacks keep their defaults; a null slice
// clears it, as before.
func TestOpenKeepsDefaultsForMissingKeys(t *testing.T) {
	dir := t.TempDir()
	doc := `{"server":{"port":1234,"machineIdentifier":"m"},"quality":{"rules":null},"cache":{"budgetBytes":123456789012}}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := s.Get()
	d := Defaults(dir)
	if c.Server.Port != 1234 || c.Server.MachineIdentifier != "m" || c.Server.FriendlyName != d.Server.FriendlyName {
		t.Fatalf("server = %+v", c.Server)
	}
	if c.Quality.Rules != nil || len(c.Quality.Profiles) != len(d.Quality.Profiles) || c.Quality.Default != d.Quality.Default {
		t.Fatalf("quality = %+v", c.Quality)
	}
	if c.Cache.BudgetBytes != 123456789012 || c.Cache.Dir != d.Cache.Dir {
		t.Fatalf("cache = %+v", c.Cache)
	}
	if c.Catalog.Language != d.Catalog.Language || c.Transcode.MaxTranscodes != d.Transcode.MaxTranscodes {
		t.Fatalf("missing sections lost their defaults: %+v %+v", c.Catalog, c.Transcode)
	}
}

func TestExistingConfigWithoutDiscMenusKeepsMenusOn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"server":{"port":32400}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if !s.Read().DiscMenus.On() {
		t.Fatal("disc menus defaulted off for an existing config without discMenus")
	}
}

func TestOpenDropsPerAppServerNames(t *testing.T) {
	dir := t.TempDir()
	doc := `{"server":{"friendlyName":"Living Room"},"frontends":{"jellyfin":{"enabled":true,"settings":{"serverName":"House","discovery":true}},"emby":{"enabled":true,"settings":{"serverName":"Downstairs"}}}}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := s.Get()
	if c.Server.FriendlyName != "Living Room" {
		t.Fatalf("friendly name = %q", c.Server.FriendlyName)
	}
	if _, ok := c.Frontends["jellyfin"].Settings["serverName"]; ok || c.Frontends["jellyfin"].Settings["discovery"] != true {
		t.Fatalf("jellyfin settings = %#v", c.Frontends["jellyfin"].Settings)
	}
	if _, ok := c.Frontends["emby"].Settings["serverName"]; ok {
		t.Fatalf("emby settings = %#v", c.Frontends["emby"].Settings)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "serverName") || strings.Contains(string(raw), "House") || strings.Contains(string(raw), "Downstairs") {
		t.Fatalf("saved config still has a per-app name: %s", raw)
	}
	if err := s.Update(func(c *Config) error {
		fe := c.Frontends["jellyfin"]
		fe.Settings["serverName"] = "Again"
		c.Frontends["jellyfin"] = fe
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get().Frontends["jellyfin"].Settings["serverName"]; ok {
		t.Fatal("update kept a per-app server name")
	}
}

func TestReadOpensSealedSettingsWithoutWriting(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update(func(c *Config) error { c.Plex.Token = "secret-token"; return nil }); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	before, _ := os.ReadFile(path)
	c, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Plex.Token != "secret-token" {
		t.Fatalf("token = %q", c.Plex.Token)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("Read rewrote config.json")
	}
	if _, err := Read(t.TempDir()); err == nil {
		t.Fatal("missing config read without error")
	}
}

// Like json.Unmarshal, Open rejects data after the config document rather
// than loading the first value and later rewriting the file without it.
func TestOpenRejectsTrailingData(t *testing.T) {
	for _, doc := range []string{`{"server":{"port":1234}} {"server":{"port":5678}}`, `{"server":{"port":1234}} x`} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil {
			t.Errorf("Open(%q) succeeded", doc)
		}
	}
}

// Automatic updates are on for a new install only: stored settings that do
// not set autoUpdate (written while the default was off) stay manual, and
// an owner's explicit choice always survives.
func TestAutoUpdateDefaultsOnForNewInstallsOnly(t *testing.T) {
	open := func(doc string) Config {
		t.Helper()
		dir := t.TempDir()
		if doc != "" {
			if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return s.Read()
	}
	if !open("").Updates.AutoUpdate {
		t.Fatal("new install: automatic updates off")
	}
	for doc, want := range map[string]bool{
		`{"server":{"machineIdentifier":"m"}}`:                       false,
		`{"updates":{"enabled":true,"channel":"stable"}}`:            false,
		`{"updates":{"autoUpdate":false}}`:                           false,
		`{"updates":{"autoUpdate":true,"maintenanceStart":"02:00"}}`: true,
	} {
		if got := open(doc).Updates.AutoUpdate; got != want {
			t.Errorf("%s: autoUpdate = %v, want %v", doc, got, want)
		}
	}
	// A cluster's shared settings follow the same rule.
	shared, err := MergeShared(Defaults(t.TempDir()), []byte(`{"updates":{"channel":"stable"}}`))
	if err != nil || shared.Updates.AutoUpdate {
		t.Fatalf("shared settings without autoUpdate: %v %v", shared.Updates.AutoUpdate, err)
	}
}
