package config

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestTelemetryDefaultsOff(t *testing.T) {
	t.Setenv(TelemetryEnabledEnv, "")
	t.Setenv(TelemetryEndpointEnv, "")
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := store.Get().Telemetry; got.Enabled || got.Endpoint != "" {
		t.Fatalf("telemetry defaults = %+v, want off with no endpoint", got)
	}
	if store.EnvironmentLock("telemetry.enabled") != "" || store.EnvironmentLock("telemetry.endpoint") != "" {
		t.Fatal("telemetry locked without its environment variables")
	}
}

func TestTelemetryEnvironmentLocksConsoleSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(TelemetryEnabledEnv, "")
	t.Setenv(TelemetryEndpointEnv, "")
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *Config) error {
		c.Telemetry = Telemetry{Enabled: false, Endpoint: "http://saved.example:4318"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv(TelemetryEnabledEnv, "1")
	t.Setenv(TelemetryEndpointEnv, "http://collector.example:4318")
	store, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := store.Get().Telemetry
	if !got.Enabled || got.Endpoint != "http://collector.example:4318" {
		t.Fatalf("effective telemetry = %+v, want the environment values", got)
	}
	locks := store.EnvironmentLocks()
	if locks["telemetry.enabled"] != TelemetryEnabledEnv || locks["telemetry.endpoint"] != TelemetryEndpointEnv {
		t.Fatalf("environment locks = %v", locks)
	}
	err = store.Update(func(c *Config) error {
		c.Telemetry.Enabled = false
		return nil
	})
	var lock *OperatorLockError
	if !errors.As(err, &lock) || lock.Path != "telemetry.enabled" {
		t.Fatalf("changed a locked telemetry switch: %v", err)
	}
	raw, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "collector.example") {
		t.Fatal("the environment endpoint was persisted")
	}
}

func TestTelemetryEnvironmentValues(t *testing.T) {
	for _, c := range []struct {
		enabled, endpoint string
		ok, want          bool
	}{
		{"1", "", true, true},
		{"true", "", true, true},
		{"on", "", true, true},
		{"off", "", true, false},
		{"0", "", true, false},
		{"maybe", "", false, false},
		{"", "ftp://collector.example", false, false},
		{"", "http://user:pass@collector.example", false, false},
		{"", "https://collector.example/otlp", true, false},
		{"", "https://collector.example/otlp?token=secret", false, false},
		{"", "https://collector.example/otlp#secret", false, false},
		{"", "http://:4318", false, false},
	} {
		t.Setenv(TelemetryEnabledEnv, c.enabled)
		t.Setenv(TelemetryEndpointEnv, c.endpoint)
		store, err := Open(t.TempDir())
		if (err == nil) != c.ok {
			t.Fatalf("%s=%q %s=%q: Open error = %v, want ok=%v", TelemetryEnabledEnv, c.enabled, TelemetryEndpointEnv, c.endpoint, err, c.ok)
		}
		if err == nil && store.Get().Telemetry.Enabled != c.want {
			t.Fatalf("%s=%q: enabled = %v, want %v", TelemetryEnabledEnv, c.enabled, store.Get().Telemetry.Enabled, c.want)
		}
	}
}
