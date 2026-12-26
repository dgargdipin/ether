package tvdb

import (
	"os"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func withBundledKey(t *testing.T, key string) {
	t.Helper()
	prev := BundledKey
	BundledKey = key
	t.Cleanup(func() { BundledKey = prev })
}

// The release CI build sets BundledKey with -ldflags and this variable; it
// proves the linker symbol name still matches.
func TestBundledKeyLinker(t *testing.T) {
	if expected := os.Getenv("ETHER_TEST_BUNDLED_KEY"); expected != "" {
		if got, _ := CandidateCredential(config.Catalog{}); got != expected {
			t.Fatal("release linker did not set the bundled key")
		}
		if ResolveKey(config.Catalog{}) != "" {
			t.Fatal("the bundled key turned TheTVDB on by itself")
		}
	}
}

func TestEnvironmentKeyPrecedence(t *testing.T) {
	withBundledKey(t, "")
	t.Setenv(APIKeyEnv, "")
	t.Setenv(DefaultAPIKeyEnv, "")
	owner := config.Catalog{TVDBKey: " owner "}
	if got := ResolveKey(owner); got != "owner" || KeySource(owner) != KeySourceOwner {
		t.Fatalf("without the env var: key %q source %q", got, KeySource(owner))
	}
	if got := ResolveKey(config.Catalog{}); got != "" || KeySource(config.Catalog{}) != KeySourceNone {
		t.Fatalf("no key: key %q source %q", got, KeySource(config.Catalog{}))
	}

	t.Setenv(APIKeyEnv, "  from-env  ")
	if got := ResolveKey(owner); got != "from-env" {
		t.Fatalf("env key did not take precedence over the saved key: %q", got)
	}
	if KeySource(owner) != KeySourceEnvironment || KeySource(config.Catalog{}) != KeySourceEnvironment {
		t.Fatal("env key not reported as the key source")
	}
	if got := ResolveKey(config.Catalog{TVDBDisabled: true}); got != "from-env" {
		t.Fatalf("env key did not override the off switch: %q", got)
	}

	t.Setenv(APIKeyEnv, "   ")
	if got := ResolveKey(owner); got != "owner" {
		t.Fatalf("blank env var overrode the saved key: %q", got)
	}
}

func TestBundledKeyPrecedence(t *testing.T) {
	withBundledKey(t, " bundled ")
	t.Setenv(APIKeyEnv, "")
	t.Setenv(DefaultAPIKeyEnv, "")
	on := config.Catalog{TVDBBuiltIn: true}

	if got, operator := ResolveCredential(on); got != "bundled" || !operator || KeySource(on) != KeySourceBuiltIn {
		t.Fatalf("bundled key: key %q operator %v source %q", got, operator, KeySource(on))
	}
	owner := config.Catalog{TVDBKey: "owner", TVDBBuiltIn: true}
	if got, operator := ResolveCredential(owner); got != "owner" || operator || KeySource(owner) != KeySourceOwner {
		t.Fatalf("owner key below the bundled key: %q", got)
	}
	t.Setenv(DefaultAPIKeyEnv, "env-default")
	if got := ResolveKey(on); got != "env-default" {
		t.Fatalf("environment default below the bundled key: %q", got)
	}
	t.Setenv(DefaultAPIKeyEnv, "")
	t.Setenv(APIKeyEnv, "from-env")
	if got := ResolveKey(owner); got != "from-env" {
		t.Fatalf("environment key below the bundled key: %q", got)
	}
	t.Setenv(APIKeyEnv, "")
	if got := ResolveKey(config.Catalog{TVDBBuiltIn: true, TVDBDisabled: true}); got != "" {
		t.Fatalf("off switch kept the bundled key in use: %q", got)
	}
}

// An existing server has no TheTVDB key and never chose TheTVDB. A build that
// carries a key must leave TheTVDB off there, so the server's metadata
// provider and episode order stay exactly as they were.
func TestBundledKeyNeverTurnsTVDBOn(t *testing.T) {
	withBundledKey(t, "bundled")
	t.Setenv(APIKeyEnv, "")
	t.Setenv(DefaultAPIKeyEnv, "")
	existing := config.Catalog{Language: "en-US"}
	if Enabled(existing) || ResolveKey(existing) != "" {
		t.Fatal("the bundled key turned TheTVDB on for a server that never chose it")
	}
	if KeySource(existing) != KeySourceBuiltIn {
		t.Fatalf("the console was not told a built-in key is available: %q", KeySource(existing))
	}
	if key, operator := CandidateCredential(existing); key != "bundled" || !operator {
		t.Fatal("a connection test could not use the bundled key")
	}
	source := NewCatalogSource(t.TempDir(), func() config.Catalog { return existing })
	if source.Configured() {
		t.Fatal("the TheTVDB source reported itself configured from the bundled key alone")
	}
	existing.TVDBBuiltIn = true
	if !source.Configured() {
		t.Fatal("turning TheTVDB on did not use the bundled key")
	}
}

func TestCatalogSourceKeepsCredentialWhilePaused(t *testing.T) {
	withBundledKey(t, "")
	t.Setenv(APIKeyEnv, "")
	t.Setenv(DefaultAPIKeyEnv, "")
	cfg := config.Catalog{TVDBKey: "saved-owner-key", Language: "en", TVDBDisabled: true}
	source := NewCatalogSource(t.TempDir(), func() config.Catalog { return cfg })
	if source.Configured() {
		t.Fatal("paused source reported as configured")
	}
	cfg.TVDBDisabled = false
	if key, operator := source.credential(); key != "saved-owner-key" || operator {
		t.Fatal("resumed source did not restore the owner credential")
	}
	cfg.TVDBDisabled = true
	t.Setenv(APIKeyEnv, "env-key")
	if key, operator := source.credential(); key != "env-key" || !operator {
		t.Fatal("environment credential did not override the pause")
	}
}
