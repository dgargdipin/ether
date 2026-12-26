package main

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/placement"
)

func TestEffectiveClusterDatabaseUsesEnv(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()

	plain := effectiveClusterDatabase(cfg, func(string) string { return "" })
	if plain.IsPostgres() {
		t.Fatalf("expected sqlite without env override, got %+v", plain)
	}

	const wantURL = "postgres://ether:secret@127.0.0.1:5432/ether?sslmode=disable"
	env := func(key string) string {
		if key == config.DatabaseURLEnv {
			return wantURL
		}
		return ""
	}
	effective := effectiveClusterDatabase(cfg, env)
	if !effective.IsPostgres() || effective.Driver != config.DatabasePostgres || effective.URL != wantURL {
		t.Fatalf("effective database = %+v, want postgres with %q", effective, wantURL)
	}
}

func TestClusterSubcommandsHonorDatabaseURLEnv(t *testing.T) {
	dataDir := t.TempDir()
	cfg, err := config.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Close()

	t.Setenv(config.DatabaseURLEnv, "postgres://127.0.0.1:1/ether?sslmode=disable")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	err = raiseLedgerQuota(ctx, dataDir, 4096, 8192, log)
	if err == nil || !strings.Contains(err.Error(), "cannot open cluster database") {
		t.Fatalf("raiseLedgerQuota with %s = %v, want database open attempt", config.DatabaseURLEnv, err)
	}

	err = retireClusterNode(ctx, dataDir, placement.Target{NodeID: "node-1", Boot: "boot-1"}, "ticket-1", log)
	if err == nil || !strings.Contains(err.Error(), "cannot open cluster database") {
		t.Fatalf("retireClusterNode with %s = %v, want database open attempt", config.DatabaseURLEnv, err)
	}
}
