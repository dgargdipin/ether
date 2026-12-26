package app

import (
	"os"
	"path/filepath"

	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/fanart"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

func TestSupportSecretsRedactTMDBEnvKey(t *testing.T) {
	t.Setenv(tmdb.APIKeyEnv, "env-tmdb-key")
	if !slices.Contains(supportSecrets(config.Config{}), "env-tmdb-key") {
		t.Fatal("support bundles would not redact ETHER_TMDB_API_KEY")
	}
}

func TestSupportSecretsIncludeMetadataDefaults(t *testing.T) {
	t.Setenv(tmdb.DefaultAPIKeyEnv, "direct-default-key")
	t.Setenv(tvdb.DefaultAPIKeyEnv, "")
	file := filepath.Join(t.TempDir(), "tvdb")
	if err := os.WriteFile(file, []byte("file-default-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tvdb.DefaultAPIKeyEnv+"_FILE", file)
	got := supportSecrets(config.Config{})
	for _, key := range []string{"direct-default-key", "file-default-key"} {
		if !slices.Contains(got, key) {
			t.Fatal("support redaction omitted a metadata default")
		}
	}
}

func TestFanartSecretsAreProtectedInSupportFiles(t *testing.T) {
	t.Setenv(fanart.APIKeyEnv, "project-fanart-test")
	cfg := config.Config{Catalog: config.Catalog{FanartKey: "personal-fanart-test"}}
	secrets := supportSecrets(cfg)
	for _, credential := range []string{"project-fanart-test", "personal-fanart-test"} {
		if !slices.Contains(secrets, credential) {
			t.Fatal("support redaction omitted a Fanart.tv credential")
		}
	}
}
