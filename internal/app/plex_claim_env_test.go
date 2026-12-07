package app

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestClaimFromEnvironmentPersistsAndSkipsNextStart(t *testing.T) {
	const code = "claim-test-secret"
	const token = "plex-server-test-secret"
	ctx := context.Background()
	dir := t.TempDir()
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var exchanges atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/claim/exchange":
			if r.Method != http.MethodPost || r.Header.Get("X-Plex-Provides") != "server" {
				t.Error("claim exchange must use the Plex server identity")
			}
			exchanges.Add(1)
			if r.URL.Query().Get("token") != code {
				http.Error(w, "bad claim code", http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, "<user><authentication-token>"+token+"</authentication-token></user>")
		case "/api/v2/user":
			if r.Header.Get("X-Plex-Token") != token {
				t.Error("owner lookup did not use the server token")
			}
			fmt.Fprint(w, `{"id":42,"username":"owner"}`)
		case "/api/v2/features":
			fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected Plex request path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	newApp := func() *App {
		t.Helper()
		cfg, err := config.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		db, err := store.OpenMemory(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		users, err := auth.New(ctx, db, auth.Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(users.Close)
		if err := users.BootstrapOwner(ctx, cfg.Read().Plex); err != nil {
			t.Fatal(err)
		}
		registrar, err := plextv.NewRegistrar(plextv.RegistrarOptions{
			Config: cfg, BaseURL: srv.URL, Users: users, Logger: log,
		})
		if err != nil {
			t.Fatal(err)
		}
		return &App{cfg: cfg, users: users, registrar: registrar, log: log}
	}

	t.Setenv(config.PlexClaimEnv, "claim-expired-test-secret")
	first := newApp()
	first.claimFromEnvironment(ctx)
	if p := first.cfg.Read().Plex; p.Claimed || p.Token != "" || p.OwnerPlexID != 0 {
		t.Fatal("failed claim changed the Plex connection")
	}
	t.Setenv(config.PlexClaimEnv, code)
	first.claimFromEnvironment(ctx)
	if owner, err := first.users.Owner(ctx); err != nil || owner.PlexID != 42 {
		t.Fatalf("owner was not installed: %v", err)
	}

	restarted := newApp()
	restarted.claimFromEnvironment(ctx)
	p := restarted.cfg.Read().Plex
	if exchanges.Load() != 2 || !p.Claimed || !p.ClaimedFromEnvironment || p.Token != token ||
		p.OwnerPlexID != 42 || p.OwnerUsername != "owner" {
		t.Fatal("restart did not reuse the saved Plex connection")
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{code, token, "claim-expired-test-secret"} {
		if strings.Contains(logs.String(), secret) || bytes.Contains(data, []byte(secret)) {
			t.Fatal("claim credentials appeared in logs or plaintext config")
		}
	}
}
