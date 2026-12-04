package main

import (
	"bytes"
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestOwnerResetRecoversExistingPlexOwner(t *testing.T) {
	t.Setenv(config.DatabaseURLEnv, "")
	ctx := context.Background()
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Plex.OwnerPlexID = 42
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var db *sql.DB
	if rawURL := os.Getenv(store.TestPostgresEnv); rawURL != "" {
		db = store.OpenTest(t)
		var schema string
		if err := db.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
			t.Fatal(err)
		}
		dbURL, err := url.Parse(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		query := dbURL.Query()
		query.Set("search_path", schema)
		dbURL.RawQuery = query.Encode()
		t.Setenv(config.DatabaseURLEnv, dbURL.String())
	} else {
		db, err = store.Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
	}
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer users.Close()
	if err := users.SetOwner(ctx, plextv.Account{ID: 42, Username: "plex-owner"}, ""); err != nil {
		t.Fatal(err)
	}
	owner, err := users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(db)
	if err != nil {
		t.Fatal(err)
	}
	reset := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := runOwner(append([]string{"reset"}, args...), dir, &stdout, &stderr); code != 0 {
			t.Fatalf("owner reset exit %d: %s", code, &stderr)
		}
		line, password, ok := strings.Cut(strings.TrimSpace(stdout.String()), "\nPassword: ")
		if !ok || line != "Username: local-owner" {
			t.Fatal("owner reset did not return the expected local credential")
		}
		id, _, err := local.Authenticate(ctx, "local-owner", password)
		if err != nil || id != owner.ID {
			t.Fatalf("reset credential resolved to viewer %d, expected %d: %v", id, owner.ID, err)
		}
		return password
	}
	first := reset("--username", "local-owner")
	reset()
	if _, _, err := local.Authenticate(ctx, "local-owner", first); err == nil {
		t.Fatal("old password still works after reset")
	}
	persisted, err := config.Read(dir)
	if err != nil || !persisted.SetupComplete || persisted.Plex.Claimed || persisted.Plex.OwnerPlexID != 42 {
		t.Fatalf("owner reset changed setup or Plex identity: %v", err)
	}
}
