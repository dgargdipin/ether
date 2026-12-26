package admin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

func TestMetadataDefaultsPrecedenceAndPersistence(t *testing.T) {
	t.Setenv(tmdb.APIKeyEnv, "")
	t.Setenv(tvdb.APIKeyEnv, "")
	for _, tc := range []struct {
		name, override, fallback string
		resolve                  func(string) string
		source                   func(string) string
	}{
		{"TMDB", tmdb.APIKeyEnv, tmdb.DefaultAPIKeyEnv,
			func(key string) string { return tmdb.ResolveKey(config.Catalog{TMDBKey: key}) },
			func(key string) string { return tmdb.KeySource(config.Catalog{TMDBKey: key}) }},
		{"TheTVDB", tvdb.APIKeyEnv, tvdb.DefaultAPIKeyEnv,
			func(key string) string { return tvdb.ResolveKey(config.Catalog{TVDBKey: key}) },
			func(key string) string { return tvdb.KeySource(config.Catalog{TVDBKey: key}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.override, "")
			t.Setenv(tc.fallback, "")
			dir := t.TempDir()
			file := filepath.Join(dir, "secret")
			if err := os.WriteFile(file, []byte("file-default-secret\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(tc.fallback+"_FILE", file)
			if got := tc.resolve(""); got != "file-default-secret" || tc.source("") != "built-in" {
				t.Fatal("file default should be reported as built in")
			}
			t.Setenv(tc.fallback, "direct-default-secret")
			if got := tc.resolve(""); got != "direct-default-secret" {
				t.Fatal("direct default should take precedence over the file")
			}
			if got := tc.resolve("owner-secret"); got != "owner-secret" || tc.source("owner-secret") != "owner" {
				t.Fatal("owner key should take precedence over the default")
			}
			var next, prev config.Config
			next.Catalog.TMDBKey, next.Catalog.TVDBKey = "owner-secret", "owner-secret"
			if errs := (&Handler{}).validateEnvironmentLocks(next, prev); len(errs) > 0 {
				t.Fatalf("environment defaults locked owner edits: %+v", errs)
			}
			t.Setenv(tc.override, "override-secret")
			if got := tc.resolve("owner-secret"); got != "override-secret" || tc.source("owner-secret") != "environment" {
				t.Fatal("legacy override should retain precedence")
			}
			store, err := config.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if cfg := store.Get().Catalog; cfg.TMDBKey != "" || cfg.TVDBKey != "" {
				t.Fatal("environment keys entered the stored catalogue")
			}
			raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "default-secret") {
				t.Fatal("environment default was persisted")
			}
		})
	}
	t.Setenv(tmdb.DefaultAPIKeyEnv, "direct-default-secret")
	if tmdb.ResolveKey(config.Catalog{TMDBDisabled: true}) != "" {
		t.Fatal("disabled TMDB resolved a key")
	}
}
