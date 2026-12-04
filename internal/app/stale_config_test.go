package app

import (
	"bytes"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestStartupWithStaleDebridge(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/config/stale-debridge.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	a, err := New(t.Context(), Options{
		DataDir:    dir,
		Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
		plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if stats := a.debrid.Stats(); a.debrid.Enabled() || len(stats) > 0 {
		t.Fatalf("invalid provider entered the service: %+v", stats)
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Server.FriendlyName = "Recovered server"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Debrid.Providers[0].BaseURL = "https://debridge.example.com"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !a.debrid.Enabled() {
		t.Fatal("repair did not activate the provider")
	}
	a.Close()
	if count := strings.Count(logs.String(), "field=debrid.providers[0].baseUrl"); count != 1 {
		t.Fatalf("logged the stale field %d times", count)
	}
}
