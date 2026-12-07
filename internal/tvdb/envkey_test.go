package tvdb

import "testing"

func TestEnvironmentKeyPrecedence(t *testing.T) {
	t.Setenv(APIKeyEnv, "")
	if got := ResolveKey(" owner "); got != "owner" || KeySource("owner") != KeySourceOwner {
		t.Fatalf("without the env var: key %q source %q", got, KeySource("owner"))
	}
	if got := ResolveKey(""); got != "" || KeySource("") != KeySourceNone {
		t.Fatalf("no key: key %q source %q", got, KeySource(""))
	}

	t.Setenv(APIKeyEnv, "  from-env  ")
	if got := ResolveKey("owner"); got != "from-env" {
		t.Fatalf("env key did not take precedence over the saved key: %q", got)
	}
	if KeySource("owner") != KeySourceEnvironment || KeySource("") != KeySourceEnvironment {
		t.Fatal("env key not reported as the key source")
	}

	t.Setenv(APIKeyEnv, "   ")
	if got := ResolveKey("owner"); got != "owner" {
		t.Fatalf("blank env var overrode the saved key: %q", got)
	}
}

func TestSwitchableSourceKeepsCredentialWhilePaused(t *testing.T) {
	t.Setenv(APIKeyEnv, "")
	active := false
	source := NewSwitchableSource(t.TempDir(), func() (string, string, bool) {
		return "saved-owner-key", "en", active
	})
	if source.Configured() {
		t.Fatal("paused source reported as configured")
	}
	active = true
	if key, operator := source.credential(); key != "saved-owner-key" || operator {
		t.Fatal("resumed source did not restore the owner credential")
	}
	active = false
	t.Setenv(APIKeyEnv, "env-key")
	if key, operator := source.credential(); key != "env-key" || !operator {
		t.Fatal("environment credential did not override the pause")
	}
}
