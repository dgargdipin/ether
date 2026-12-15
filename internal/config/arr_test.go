package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestArrIntegrationProvisioning(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.json")
	etherPath := filepath.Join(dir, "shows")
	etherMountPath := filepath.Join(dir, "zurg")
	keyFile := "sonarr.key"
	data, err := json.Marshal(sourcesFile{ArrIntegrations: []arrSourceEntry{{
		APIKeyFile: &keyFile,
		ArrIntegration: ArrIntegration{
			ID: "file", Kind: "sonarr", Name: "File shows", URL: "http://sonarr:8989/", Mode: "full",
			ArrSyncSettings: ArrSyncSettings{
				ArrPath: "/shows", EtherPath: etherPath,
				ArrMountPath: "/debrid", EtherMountPath: etherMountPath,
			},
			DownloadClient: ArrDownloadClient{EtherURL: "http://ether:32450", RemotePath: "/downloads"},
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte(`"apiKeyFile":`), []byte(`"tagIds":[],"apiKeyFile":`), 1)
	if err := os.WriteFile(sources, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sonarr.key"), []byte("sonarr-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(SourcesFileEnv, sources)
	t.Setenv(ArrIntegrationsEnv, `[{"id":"env","kind":"radarr","name":"Env movies","url":"http://radarr:7878","apiKey":"env-key","handleDownloads":false}]`)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := s.Read()
	if len(cfg.ArrIntegrations) != 2 || !slices.Equal(cfg.SourceFileLocks().ArrIntegrations, []string{"file", "env"}) ||
		cfg.ArrIntegrations[0].URL != "http://sonarr:8989" || cfg.ArrIntegrations[0].APIKey != "sonarr-key" {
		t.Fatal("file and environment connections were not normalized and locked")
	}
	if file, env := cfg.ArrIntegrations[0], cfg.ArrIntegrations[1]; file.Mode != "full" ||
		file.ArrPath != "/shows" || file.EtherPath != etherPath ||
		!slices.Equal(file.MountPairs, []ArrMountPair{{ArrPath: "/debrid", EtherPath: etherMountPath}}) || env.Mode != "readonly" ||
		!file.HandlesDownloads() || file.DownloadClient.RemotePath != "/downloads" || env.HandleDownloads == nil || *env.HandleDownloads ||
		!slices.Equal(cfg.SourceFileLocks().ArrEnvironment, []string{"env"}) {
		t.Fatalf("mount mapping or default mode was not normalized: %s, %s", file.Mode, env.Mode)
	}
	if err := s.Update(func(c *Config) error {
		c.ArrIntegrations[0].APIKey = "changed"
		return nil
	}); err == nil {
		t.Fatal("file connection was editable")
	}
	if err := s.Update(func(c *Config) error {
		c.ArrIntegrations = append(c.ArrIntegrations, ArrIntegration{
			ID: "local", Kind: "radarr", Name: "Local", URL: "http://radarr-4k:7878", APIKey: "local-key",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("sonarr-key")) || bytes.Contains(raw, []byte("env-key")) ||
		bytes.Contains(raw, []byte("local-key")) || !ContainsSealed(raw) {
		t.Fatal("connection credentials were not omitted or sealed")
	}
	if cfg, err := Read(dir); err != nil || len(cfg.ArrIntegrations) != 3 ||
		cfg.ArrIntegrations[0].APIKey != "local-key" {
		t.Fatalf("reopen connections: %v", err)
	}
	t.Setenv(ArrIntegrationsEnv, `[{"id":"invalid","kind":"radarr","name":"Movies","url":"file:///media","apiKey":"key"}]`)
	if _, err := Open(dir); err == nil {
		t.Fatal("invalid environment connection was accepted")
	}
}
