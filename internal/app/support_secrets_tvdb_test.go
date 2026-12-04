package app

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

func TestSupportSecretsRedactTVDBEnvKey(t *testing.T) {
	t.Setenv(tvdb.APIKeyEnv, "env-tvdb-key")
	if !slices.Contains(supportSecrets(config.Config{}), "env-tvdb-key") {
		t.Fatal("support bundles would not redact ETHER_TVDB_API_KEY")
	}
}
