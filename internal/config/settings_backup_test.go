package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestResetStartupSettingKeepsPreviousSettings(t *testing.T) {
	t.Setenv(NodeRolesEnv, "")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	raw := []byte(`{"server":{"nodeRoles":["invalid"],"port":32450},"plex":{"token":"ether-sealed:opaque"},"futureSetting":{"preserve":true}}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(NodeRolesEnv, "full")
	if err := ResetStartupSetting(dir, "server.nodeRoles"); err == nil {
		t.Fatal("reset overrode the environment")
	}
	t.Setenv(NodeRolesEnv, "")
	if err := ResetStartupSetting(dir, "plex.token"); err == nil {
		t.Fatal("reset accepted an unrelated setting")
	}
	if err := ResetStartupSetting(dir, "server.nodeRoles"); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(filepath.Join(dir, previousSettingsFile))
	if err != nil || string(saved) != string(raw) {
		t.Fatalf("backup = %q, %v", saved, err)
	}
	saved, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Server        map[string]any
		Plex          map[string]any
		FutureSetting map[string]any
	}
	if err := json.Unmarshal(saved, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Server) != 1 || doc.Server["port"] != float64(32450) || doc.Plex["token"] != "ether-sealed:opaque" || doc.FutureSetting["preserve"] != true {
		t.Fatalf("reset changed unrelated settings: %s", saved)
	}
}
