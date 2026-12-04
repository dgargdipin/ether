package app

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/webclient"
)

func newClientsTestApp(t *testing.T, dataDir string, mutate func(*config.Config)) (*App, *bytes.Buffer) {
	t.Helper()
	store, err := config.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		if err := store.Update(func(c *config.Config) error { mutate(c); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	a := &App{
		opts: Options{DataDir: dataDir, Version: "0.3.29"},
		cfg:  store,
		log:  log,
	}
	return a, &buf
}

func seedClientsDir(t *testing.T, dir string) {
	t.Helper()
	velaDir := filepath.Join(dir, "vela")
	if err := os.MkdirAll(velaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(velaDir, "index.html"), []byte("<html>vela</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(velaDir, ".ether-release.json"), []byte(`{"version":"0.4.5"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	jfRoot := filepath.Join(dir, "jellyfin-web")
	jfVer := filepath.Join(jfRoot, webclient.Version)
	if err := os.MkdirAll(jfVer, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jfVer, "index.html"), []byte("<html>jellyfin</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("%s %s %d\n", webclient.Version, webclient.SHA256, webclient.Size)
	if err := os.WriteFile(filepath.Join(jfRoot, "version-"+webclient.Version+".sha256"), []byte(marker), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestClientsDirEnvWritable(t *testing.T) {
	dataDir := t.TempDir()
	customDir := t.TempDir()
	t.Setenv(config.ClientsDirEnv, customDir)

	a, _ := newClientsTestApp(t, dataDir, func(c *config.Config) {
		c.Frontends = map[string]config.Frontend{
			"vela":     {Enabled: true},
			"jellyfin": {Enabled: true},
		}
	})
	if got := a.frontendClientsDir(); got != customDir {
		t.Fatalf("frontendClientsDir() = %q, want %q", got, customDir)
	}
	if a.clientsDirReadOnly() {
		t.Fatal("writable ETHER_CLIENTS_DIR reported read-only")
	}
	st := a.clientsStatusValue()
	if !st.FromEnvironment || st.ReadOnly || st.Variable != config.ClientsDirEnv {
		t.Fatalf("unexpected writable status: %+v", st)
	}
	if st.Vela.Missing || st.JellyfinWeb.Missing {
		t.Fatalf("writable clients dir should not flag missing health errors: %+v", st)
	}
	if vst := a.velaManager().Status(); vst.ManagedByEnvironment {
		t.Fatalf("writable dir should not mark Vela managedByEnvironment: %+v", vst)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "clients")); !os.IsNotExist(err) {
		t.Fatalf("dataDir/clients should not be created when ETHER_CLIENTS_DIR is set: %v", err)
	}
}

func TestClientsDirEnvReadOnlyPreseededAndMissing(t *testing.T) {
	// 1. Pre-seeded read-only directory: both clients ready, zero writes to dataDir/clients.
	dataDir := t.TempDir()
	roSeeded := t.TempDir()
	seedClientsDir(t, roSeeded)
	if err := os.Chmod(roSeeded, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roSeeded, 0o755) })
	t.Setenv(config.ClientsDirEnv, roSeeded)

	a, logs := newClientsTestApp(t, dataDir, func(c *config.Config) {
		c.Frontends = map[string]config.Frontend{
			"vela":     {Enabled: true},
			"jellyfin": {Enabled: true},
		}
	})
	if !a.clientsDirReadOnly() {
		t.Fatal("expected read-only detection for 0555 dir")
	}
	st := a.clientsStatusValue()
	if !st.FromEnvironment || !st.ReadOnly || !st.Vela.Ready || st.Vela.Missing || st.Vela.Version != "0.4.5" || !st.JellyfinWeb.Ready || st.JellyfinWeb.Missing || st.JellyfinWeb.Version != webclient.Version {
		t.Fatalf("unexpected preseeded read-only status: %+v", st)
	}
	a.logClientsDirStatus()
	if logs.Len() != 0 {
		t.Fatalf("expected no warnings when preseeded clients exist, got: %s", logs.String())
	}
	// ensureVelaInstalled exits immediately without blocking or downloading.
	done := make(chan struct{})
	go func() {
		a.ensureVelaInstalled(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ensureVelaInstalled did not return immediately in read-only mode")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "clients")); !os.IsNotExist(err) {
		t.Fatalf("dataDir/clients should not exist: %v", err)
	}

	// 2. Empty read-only directory: enabled clients reported missing in status, logs, and health.
	dataDir2 := t.TempDir()
	roEmpty := t.TempDir()
	if err := os.Chmod(roEmpty, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roEmpty, 0o755) })
	t.Setenv(config.ClientsDirEnv, roEmpty)

	a2, logs2 := newClientsTestApp(t, dataDir2, func(c *config.Config) {
		c.Frontends = map[string]config.Frontend{
			"vela":     {Enabled: true},
			"jellyfin": {Enabled: true},
		}
	})
	st2 := a2.clientsStatusValue()
	if !st2.ReadOnly || !st2.Vela.Missing || !st2.JellyfinWeb.Missing {
		t.Fatalf("expected both clients missing: %+v", st2)
	}
	a2.logClientsDirStatus()
	if !strings.Contains(logs2.String(), "vela") || !strings.Contains(logs2.String(), "jellyfin") {
		t.Fatalf("expected startup warnings for missing clients, got: %s", logs2.String())
	}
	if summary := missingClientsSummary(st2); !strings.Contains(summary, "Vela") || !strings.Contains(summary, "Jellyfin Web") || !strings.Contains(summary, config.ClientsDirEnv) {
		t.Fatalf("unexpected summary: %q", summary)
	}
	if !a2.velaManager().Status().ManagedByEnvironment {
		t.Fatal("expected Vela manager to be marked managedByEnvironment")
	}
	if _, err := os.Stat(filepath.Join(dataDir2, "clients")); !os.IsNotExist(err) {
		t.Fatalf("dataDir2/clients should not be created: %v", err)
	}
}
